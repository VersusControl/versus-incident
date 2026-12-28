// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { useState } from "react";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { ApiError } from "@/lib/api";
import { RejectDialog } from "./RejectDialog";
import { firstReviewDay, reasonProblem, reviewProblem } from "./issueWords";

// The reject dialog as a keyboard user and a careless typist meet it:
// focus stays inside, Escape cancels unless a write is in flight, focus goes
// back to the button that opened it, the reason is sent as typed (markup and
// all, the server stores plain text), characters are counted as the server
// counts them, and the review date is judged on the UTC day.

afterEach(() => {
  vi.useRealTimers();
  cleanup();
});

type Body = { reason: string; review_on?: string };

/** A page with the button that opens the dialog, as the queue and the issue page have. */
function Opener({ onReject, pending = false, error = null }: { onReject: (b: Body) => void; pending?: boolean; error?: unknown }) {
  const [open, setOpen] = useState(false);
  const [renders, setRenders] = useState(0);
  return (
    <div>
      <button type="button" onClick={() => setOpen(true)}>
        Reject…
      </button>
      <button type="button" onClick={() => setRenders((n) => n + 1)} data-rerender>
        Re-render {renders}
      </button>
      {open && (
        <RejectDialog
          count={1}
          // A new function every render, as the pages pass it.
          onCancel={() => setOpen(false)}
          onReject={onReject}
          pending={pending}
          error={error}
        />
      )}
    </div>
  );
}

async function openDialog(props: Parameters<typeof Opener>[0]) {
  const user = userEvent.setup();
  const view = render(<Opener {...props} />);
  const opener = screen.getByRole("button", { name: "Reject…" });
  await user.click(opener);
  const dialog = await screen.findByRole("dialog", { name: "Reject this issue" });
  return { user, view, opener, dialog };
}

describe("reject dialog from the keyboard", () => {
  it("opens with focus on the reason field, not Close", async () => {
    const { dialog } = await openDialog({ onReject: vi.fn() });
    expect(document.activeElement).toBe(within(dialog).getByLabelText("Why doesn’t this apply?"));
  });

  it("keeps Tab and Shift+Tab inside the dialog", async () => {
    const { user, dialog } = await openDialog({ onReject: vi.fn() });
    expect(dialog.contains(document.activeElement)).toBe(true);
    const order: string[] = [];
    for (let i = 0; i < 7; i++) {
      const el = document.activeElement as HTMLElement;
      order.push(el.getAttribute("aria-label") || el.textContent || el.tagName);
      expect(dialog.contains(el)).toBe(true);
      await user.tab();
    }
    // It opens in the reason; then review date, Cancel, Reject, Close, and round to the reason.
    expect(order[0]).toBe("TEXTAREA");
    expect(order[1]).toBe("INPUT");
    expect(order.slice(2, 6)).toEqual(["Cancel", "Reject", "Close dialog", "TEXTAREA"]);
    // Shift+Tab on the first control goes round to the last.
    act(() => within(dialog).getByRole("button", { name: "Close dialog" }).focus());
    await user.tab({ shift: true });
    expect(document.activeElement?.textContent).toBe("Reject");
    await user.tab({ shift: true });
    expect(document.activeElement?.textContent).toBe("Cancel");
  });

  it("cancels on Escape and gives focus back to the button that opened it", async () => {
    const onReject = vi.fn();
    const { user, opener } = await openDialog({ onReject });
    await user.keyboard("{Escape}");
    expect(screen.queryByRole("dialog")).toBeNull();
    expect(document.activeElement).toBe(opener);
    expect(onReject).not.toHaveBeenCalled();
  });

  it("does not close on Escape or a backdrop click while the reject is being sent", async () => {
    const { user, dialog } = await openDialog({ onReject: vi.fn(), pending: true });
    await user.keyboard("{Escape}");
    expect(screen.getByRole("dialog")).toBe(dialog);
    fireEvent.click(dialog.parentElement as HTMLElement);
    expect(screen.getByRole("dialog")).toBe(dialog);
    expect(within(dialog).getByRole("button", { name: "Rejecting…" })).toHaveProperty("disabled", true);
  });

  it("keeps the caret in the reason while the page behind re-renders", async () => {
    const { user, dialog } = await openDialog({ onReject: vi.fn() });
    const reason = within(dialog).getByLabelText("Why doesn’t this apply?");
    await user.click(reason);
    await user.keyboard("Kept on purpose");
    // The page behind re-renders (a refresh, a toast) with a new onCancel.
    act(() => (document.querySelector("[data-rerender]") as HTMLButtonElement).click());
    expect(document.activeElement).toBe(reason);
    await user.keyboard(" for now");
    expect((reason as HTMLTextAreaElement).value).toBe("Kept on purpose for now");
  });

  it("rejects with Enter on the Reject button, sending the trimmed reason", async () => {
    const onReject = vi.fn();
    const { user, dialog } = await openDialog({ onReject });
    // The dialog opens with the caret in the reason: type straight away.
    await user.keyboard("  Static site, public on purpose  ");
    // Enter in the reason is a new line, never a send.
    await user.keyboard("{Enter}");
    expect(onReject).not.toHaveBeenCalled();
    while (document.activeElement?.textContent !== "Reject") await user.tab();
    await user.keyboard("{Enter}");
    expect(onReject).toHaveBeenCalledTimes(1);
    expect(onReject).toHaveBeenCalledWith({ reason: "Static site, public on purpose", review_on: undefined });
    expect(dialog.querySelector("[data-reason-error]")?.textContent).toBe("");
  });

  it("announces a refused reason in an alert tied to the field", async () => {
    const onReject = vi.fn();
    const { user, dialog } = await openDialog({ onReject });
    while (document.activeElement?.textContent !== "Reject") await user.tab();
    await user.keyboard("{Enter}");
    const reason = within(dialog).getByLabelText("Why doesn’t this apply?");
    expect(reason.getAttribute("aria-invalid")).toBe("true");
    const help = document.getElementById(reason.getAttribute("aria-describedby") ?? "");
    expect(within(help as HTMLElement).getByRole("alert").textContent).toBe("Write at least 3 characters");
    expect(onReject).not.toHaveBeenCalled();
  });
});

describe("reject reason as typed", () => {
  it.each([
    ["a script tag", "<script>alert(1)</script> is how the vendor page loads"],
    ["an image with a handler", '<img src=x onerror="alert(1)"> test bucket'],
    ["markdown with a script link", "**Public** on [purpose](javascript:alert(1)) see `docs`"],
    ["an HTML entity", "&lt;b&gt; stays &amp; as typed"],
  ])("sends %s exactly, as text, and adds no element", async (_, text) => {
    const onReject = vi.fn();
    const { dialog } = await openDialog({ onReject });
    fireEvent.change(within(dialog).getByLabelText("Why doesn’t this apply?"), { target: { value: text } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    expect(onReject).toHaveBeenCalledWith({ reason: text, review_on: undefined });
    expect(document.querySelector("script, img")).toBeNull();
  });

  it("counts long Unicode by characters, as the server does, and never cuts it", async () => {
    const onReject = vi.fn();
    const { dialog } = await openDialog({ onReject });
    const reason = within(dialog).getByLabelText("Why doesn’t this apply?") as HTMLTextAreaElement;
    const count = () => dialog.querySelector("[data-reason-count]")?.textContent;
    const submit = () => fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    // 500 characters outside the basic plane: 1,000 UTF-16 units.
    const astral = "𝒜".repeat(500);
    fireEvent.change(reason, { target: { value: astral } });
    expect(count()).toBe("500/500");
    expect(reason.value).toBe(astral);
    submit();
    expect(onReject).toHaveBeenLastCalledWith({ reason: astral, review_on: undefined });

    // A combining accent is a character of its own on the server too.
    fireEvent.change(reason, { target: { value: "e\u0301".repeat(251) } });
    expect(count()).toBe("502/500");
    submit();
    expect(dialog.querySelector("[data-reason-error]")?.textContent).toBe("Keep it to 500 characters");
    expect(onReject).toHaveBeenCalledTimes(1);

    // Mixed scripts, emoji with a variation selector and a joined emoji, in range.
    const mixed = "公開は意図的です \u2714\ufe0f مقصود \u{1F469}\u200d\u{1F4BB} Ελληνικά";
    fireEvent.change(reason, { target: { value: mixed } });
    submit();
    expect(onReject).toHaveBeenLastCalledWith({ reason: mixed, review_on: undefined });
  });

  it.each([
    ["a NUL", "bad\u0000reason"],
    ["a bidirectional isolate", "looks\u2066fine\u2069"],
    ["a byte-order mark inside", "zero\ufeffwidth no-break"],
  ])("refuses %s before sending", async (_, text) => {
    const onReject = vi.fn();
    const { dialog } = await openDialog({ onReject });
    fireEvent.change(within(dialog).getByLabelText("Why doesn’t this apply?"), { target: { value: text } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    expect(dialog.querySelector("[data-reason-error]")?.textContent).toBe("Remove hidden or control characters");
    expect(onReject).not.toHaveBeenCalled();
  });

  it.each([
    [
      "a role without the issues write permission",
      new ApiError(403, "insufficient permissions", { error: "insufficient permissions", code: "permission_required" }),
      "Your role can't reject issues. Ask an Admin or Owner to reject it, or to give you a role that can.",
    ],
    [
      "a refused reason, markup and all",
      new ApiError(400, "bad", { error: "<b>reason</b> must be plain text", code: "invalid_reason" }),
      "The reason was not accepted. Use 3 to 500 characters of plain text, then try again.",
    ],
    [
      "a refused review date",
      new ApiError(400, "bad", { error: "issues: the review date must be a day after today, YYYY-MM-DD", code: "invalid_review_date" }),
      "The review date was not accepted. Pick a day after today, then try again.",
    ],
    ["an issue already rejected", new ApiError(409, "conflict", { error: "the issue is already rejected", code: "already_rejected" }), "This issue is already rejected. Reload the page to see it."],
    ["an error it does not know", new ApiError(500, "boom", { error: "pq: relation vs_aws_issues does not exist", code: "internal" }), "The issue could not be rejected. Try again."],
  ])("explains %s in plain words, never the server's text", async (_name, error, sentence) => {
    const { dialog } = await openDialog({ onReject: vi.fn(), error });
    const shown = dialog.querySelector("[data-reject-error]")?.textContent ?? "";
    expect(shown).toBe(sentence);
    const body = error.body as { error: string; code: string };
    expect(shown).not.toContain(body.error);
    expect(shown).not.toContain(body.code);
    expect(shown).not.toMatch(/[·•∙]| \. /);
    expect(dialog.querySelector("[data-reject-error] b")).toBeNull();
  });
});

describe("review date at the UTC day boundary", () => {
  it.each([
    // One millisecond before UTC midnight, tomorrow is the next UTC day.
    ["2026-11-29T23:59:59.999Z", "2026-11-30", null],
    ["2026-11-29T23:59:59.999Z", "2026-11-29", "Pick a day after today"],
    // At UTC midnight that day has become today.
    ["2026-11-30T00:00:00.000Z", "2026-11-30", "Pick a day after today"],
    ["2026-11-30T00:00:00.000Z", "2026-12-01", null],
    // Year and month ends, and leap days.
    ["2026-12-31T23:59:59.999Z", "2027-01-01", null],
    ["2028-02-28T12:00:00Z", "2028-02-29", null],
    ["2027-02-28T12:00:00Z", "2027-02-29", "Pick a date"],
    ["2026-11-29T12:00:00Z", "2026-11-31", "Pick a date"],
    ["2026-11-29T12:00:00Z", "+02026-12-01", "Pick a date"],
    ["2026-11-29T12:00:00Z", "2026-12-1", "Pick a date"],
  ])("at %s, %s → %s", (now, day, want) => {
    expect(reviewProblem(day, new Date(now))).toBe(want);
  });

  it("offers tomorrow in UTC as the first day, whatever the browser's time zone", () => {
    const was = process.env.TZ;
    try {
      // 12:00 UTC is already the next day in Kiribati (UTC+14) and early that same day in American Samoa (UTC-11).
      for (const tz of ["Pacific/Kiritimati", "Pacific/Pago_Pago", "UTC"]) {
        process.env.TZ = tz;
        expect(firstReviewDay(new Date("2026-11-29T12:00:00Z"))).toBe("2026-11-30");
        expect(reviewProblem("2026-11-30", new Date("2026-11-29T12:00:00Z"))).toBeNull();
      }
    } finally {
      process.env.TZ = was;
    }
  });

  it("sends a review date of tomorrow just before UTC midnight, and sets the picker's first day to it", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-11-29T23:59:59.999Z"));
    const onReject = vi.fn();
    const { dialog } = await openDialog({ onReject });
    const review = within(dialog).getByLabelText("Review on") as HTMLInputElement;
    expect(review.min).toBe("2026-11-30");
    fireEvent.change(within(dialog).getByLabelText("Why doesn’t this apply?"), { target: { value: "Reviewed in the morning" } });
    fireEvent.change(review, { target: { value: "2026-11-30" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    expect(onReject).toHaveBeenCalledWith({ reason: "Reviewed in the morning", review_on: "2026-11-30" });
  });

  it("refuses the same date once UTC midnight has passed", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    vi.setSystemTime(new Date("2026-11-30T00:00:00.000Z"));
    const onReject = vi.fn();
    const { dialog } = await openDialog({ onReject });
    fireEvent.change(within(dialog).getByLabelText("Why doesn’t this apply?"), { target: { value: "Reviewed in the morning" } });
    fireEvent.change(within(dialog).getByLabelText("Review on"), { target: { value: "2026-11-30" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Reject" }));
    expect(within(dialog).getByRole("alert").textContent).toBe("Pick a day after today");
    expect(onReject).not.toHaveBeenCalled();
  });
});

describe("reason rules match the server's", () => {
  it.each([
    ["a variation selector the server keeps", "Fine \u2714\ufe0f ok", null],
    ["CRLF line ends counted as one character", `${"a".repeat(249)}\r\n${"b".repeat(250)}`, null],
    ["surrounding space not counted", `   ${"x".repeat(500)}   `, null],
    ["a no-break space inside", "kept\u00a0together", null],
    // A textarea turns a lone CR into a newline; sent another way it is refused, as on the server.
    ["a lone carriage return", "line\rbreak", "Remove hidden or control characters"],
  ])("%s", (_, text, want) => {
    expect(reasonProblem(text)).toBe(want);
  });
});
