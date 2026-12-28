package utils

import (
	"encoding/json"
	"html"
	"math"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
	"unicode/utf8"
)

const testAckURL = "https://versus.example/api/ack/42?a=1&b=2"

// longMessage is a rendered alert in the channel's own markup, dense with
// what must not be cut in half, with the acknowledge link at its end.
func longMessage(style MessageStyle) string {
	line, ack := "", ""
	switch style {
	case HTMLStyle:
		line = `<b>Pod 🧑‍💻 é:</b> a &lt; b &#34;x&#34; <a href="https://docs.example/a?b=1&amp;c=2">the runbook</a> <pre><code class="language-go">if x &amp;&amp; y</code></pre>`
		ack = `<a href="` + html.EscapeString(testAckURL) + `">Click here to acknowledge</a>`
	case SlackStyle:
		line = "*Pod 🧑‍💻 é:* a &lt; b <https://docs.example/a?b=1&amp;c=2|the runbook> `kubectl get pods` https://docs.example/bare"
		ack = "<" + SlackURL(testAckURL) + "|Click here to acknowledge>"
	case MarkdownStyle:
		line = `**Pod 🧑‍💻 é:** a \* b &#42; [the runbook](https://docs.example/a?b=1) ` + "`kubectl get pods`" + ` <at id=ou_1></at> https://docs.example/bare`
		ack = "[Click here to acknowledge](" + testAckURL + ")"
	default:
		line = "Pod 🧑‍💻 é: a < b https://docs.example/bare"
		ack = "Click here to acknowledge: " + testAckURL
	}
	return "START of the alert\n" + strings.Repeat(line+"\n", 60) + ack + "\nFooter"
}

func utf16Len(s string) int { return len(utf16.Encode([]rune(s))) }

// whole reports what is cut in half in a shortened message.
func whole(style MessageStyle, text string) string {
	if !utf8.ValidString(text) || strings.ContainsRune(text, utf8.RuneError) {
		return "a character"
	}
	for _, half := range []string{"🧑\n", "🧑‍\n", "🧑<", "🧑‍<", "🧑`", "🧑*"} {
		if strings.Contains(text, half) {
			return "a combined emoji"
		}
	}
	left := text
	drop := func(patterns ...string) {
		for _, p := range patterns {
			left = regexp.MustCompile(p).ReplaceAllString(left, "")
		}
	}
	switch style {
	case HTMLStyle:
		var open []string
		for _, tag := range regexp.MustCompile(`<(/?)(\w+)[^<>]*>`).FindAllStringSubmatch(text, -1) {
			if tag[1] == "" {
				open = append(open, tag[2])
			} else if len(open) == 0 || open[len(open)-1] != tag[2] {
				return "a tag"
			} else {
				open = open[:len(open)-1]
			}
		}
		if len(open) > 0 {
			return "the tag " + open[0]
		}
		drop(`<a href="[^"]*">(the runbook|Click here to acknowledge|Acknowledge)</a>`)
		if strings.Contains(left, "<a ") {
			return "a link"
		}
		drop(`<[^<>]*>`, `&(lt|gt|amp|#34);`)
		if strings.ContainsAny(left, "<>&") || strings.Contains(left, "the runbook") {
			return "a tag or reference"
		}
	case SlackStyle:
		drop("<https://[^<>|]*\\|(the runbook|Click here to acknowledge|Acknowledge)>", `&(lt|gt|amp);`)
		if strings.ContainsAny(left, "<>&") || strings.Count(left, "`")%2 == 1 {
			return "a link, reference or code"
		}
	case MarkdownStyle:
		drop(`\[(the runbook|Click here to acknowledge|Acknowledge)\]\(https://[^()\s]*\)`, `<at id=ou_1></at>`, `&#42;`, `\\\*`)
		if strings.ContainsAny(left, `<>&[]\`) || strings.Count(left, "`")%2 == 1 || strings.Count(left, "**")%2 == 1 {
			return "a link, mention, reference, bold or code"
		}
	}
	for _, link := range regexp.MustCompile(`https?://\S*`).FindAllString(left, -1) {
		if !strings.HasPrefix(link, "https://docs.example/bare") && link != testAckURL {
			return "the address " + link
		}
	}
	return ""
}

// A shortened message is within the limit, keeps its start and the
// acknowledge link, says that it was shortened, and holds nothing cut in
// half, wherever the limit falls.
func TestAShortenedMessageIsWhole(t *testing.T) {
	for _, style := range []MessageStyle{PlainStyle, SlackStyle, MarkdownStyle, HTMLStyle} {
		text := longMessage(style)
		for limit := 420; limit < 900; limit++ {
			got, err := MessageFit{Style: style, MaxChars: limit, AckURL: testAckURL, Notice: ShortenedIncident}.Fit(text, nil)
			if err != nil {
				t.Fatal(err)
			}
			seen := got
			if style == HTMLStyle {
				seen = html.UnescapeString(regexp.MustCompile(`<[^<>]*>`).ReplaceAllString(got, ""))
			}
			if utf16Len(seen) > limit || utf16Len(seen) < limit-250 {
				t.Fatalf("style %d, limit %d: %d characters:\n%s", style, limit, utf16Len(seen), got)
			}
			if bad := whole(style, got); bad != "" {
				t.Fatalf("style %d, limit %d cuts %s in half:\n%s", style, limit, bad, got)
			}
			if !strings.HasPrefix(got, "START of the alert\n") || strings.Count(got, ShortenedIncident) != 1 || strings.Count(got, "Click here to acknowledge") != 1 {
				t.Fatalf("style %d, limit %d lost the start, the notice or the acknowledge link:\n%s", style, limit, got)
			}
		}
		if same, _ := (MessageFit{Style: style, MaxChars: len(text), Notice: ShortenedIncident}).Fit(text, nil); same != text {
			t.Errorf("style %d: a message within the limit was changed", style)
		}
	}
}

// With no line break or space to stop at, a cut falls right beside a link, a
// reference, a mention or a combined character, never in it.
func TestACutInDenseTextIsWhole(t *testing.T) {
	for style, unit := range map[MessageStyle]string{
		PlainStyle:    "é🧑‍💻(https://docs.example/bare)",
		SlackStyle:    "é🧑‍💻&lt;x<https://docs.example/a?b=1&amp;c=2|the runbook>(https://docs.example/bare)",
		MarkdownStyle: `é🧑‍💻\*&#42;[the runbook](https://docs.example/a?b=1)<at id=ou_1></at>(https://docs.example/bare)`,
		HTMLStyle:     `é🧑‍💻&lt;<b>x&#34;</b><a href="https://docs.example/a?b=1&amp;c=2">the runbook</a>(https://docs.example/bare)`,
	} {
		text := strings.Repeat(unit, 60)
		for limit := 300; limit < 460; limit++ {
			got, _ := MessageFit{Style: style, MaxChars: limit, Notice: ShortenedIncident}.Fit(text, nil)
			if bad := whole(style, got); bad != "" {
				t.Fatalf("style %d, limit %d cuts %s in half:\n%s", style, limit, bad, got)
			}
			if style != HTMLStyle && !strings.HasPrefix(text, strings.TrimSuffix(got, "\n\n"+ShortenedIncident)) && style != MarkdownStyle {
				t.Fatalf("style %d, limit %d: not the start of the text:\n%s", style, limit, got)
			}
			for _, half := range []string{"🧑\n", "🧑\u200d\n"} {
				if strings.Contains(got, half) {
					t.Fatalf("style %d, limit %d cuts an emoji in half", style, limit)
				}
			}
			head := strings.TrimSuffix(strings.TrimSuffix(got, "**"), ShortenedIncident)
			if tail := strings.TrimRight(strings.TrimSuffix(head, "**"), "\n"); strings.HasSuffix(tail, `\`) || regexp.MustCompile(`https://docs\.example/?b?a?r?$`).MatchString(tail) {
				t.Fatalf("style %d, limit %d cuts an address or escape in half:\n%s", style, limit, got)
			}
		}
	}
}

// A kept link is not repeated, and a Markdown message stays one, since a
// Teams workflow gets another kind of request for plain text.
func TestShorteningKeepsTheKindOfMessage(t *testing.T) {
	early := "[Ack](" + testAckURL + ")\n" + strings.Repeat("word ", 400)
	got, _ := MessageFit{Style: MarkdownStyle, MaxChars: 600, AckURL: testAckURL, Notice: ShortenedIncident}.Fit(early, nil)
	if strings.Count(got, testAckURL) != 1 {
		t.Errorf("the acknowledge link is there %d times", strings.Count(got, testAckURL))
	}
	for text, markdown := range map[string]bool{strings.Repeat("word ", 400) + "**bold**": true, strings.Repeat("word ", 400): false} {
		got, _ := MessageFit{Style: MarkdownStyle, MaxChars: 600, Notice: ShortenedIncident}.Fit(text, nil)
		if ContainsMarkdownSyntax(got) != markdown {
			t.Errorf("Markdown %v became %v", markdown, !markdown)
		}
	}
}

// The acknowledge link is kept as a link of its own when it stands inside
// other markup or on an endless line.
func TestAcknowledgeLinkInsideOtherMarkup(t *testing.T) {
	filler := strings.Repeat("word ", 400)
	for _, tc := range []struct {
		style      MessageStyle
		text, want string
	}{
		{HTMLStyle, "<b>" + filler + `<a href="` + html.EscapeString(testAckURL) + `">Ack</a></b>`, `<a href="` + html.EscapeString(testAckURL) + `">Acknowledge</a>`},
		{HTMLStyle, "<b>" + filler + "\n" + `<a href="` + html.EscapeString(testAckURL) + `">Ack</a></b>`, `<a href="` + html.EscapeString(testAckURL) + `">Acknowledge</a>`},
		{SlackStyle, filler + "<" + testAckURL + "|Ack>", "<" + SlackURL(testAckURL) + "|Acknowledge>"},
		{MarkdownStyle, filler + "[Ack](" + testAckURL + ")", "[Acknowledge](" + testAckURL + ")"},
		{PlainStyle, filler + testAckURL, "Acknowledge: " + testAckURL},
	} {
		got, _ := MessageFit{Style: tc.style, MaxChars: 600, AckURL: testAckURL, Notice: ShortenedIncident}.Fit(tc.text, nil)
		if !strings.HasSuffix(got, "\n\n"+tc.want) {
			t.Errorf("ends %q, want %q", got[len(got)-200:], tc.want)
		}
		if bad := whole(tc.style, got); bad != "" {
			t.Errorf("cuts %s in half: %s", bad, got)
		}
		// A button carries the link: none is added to the text.
		none, _ := MessageFit{Style: tc.style, MaxChars: 300, AckURL: testAckURL, Notice: ShortenedIncident}.Fit(filler, nil)
		if strings.Contains(none, "cknowledge") {
			t.Errorf("a message without the link got one: %q", none)
		}
	}
}

// A limit on the request counts what JSON makes of the text.
func TestRequestLimitCountsTheEncodedText(t *testing.T) {
	build := func(s string) ([]byte, error) { return json.Marshal(map[string]string{"text": s, "again": s}) }
	for _, text := range []string{strings.Repeat("<&>\n", 5000), strings.Repeat("日本語 ", 5000), strings.Repeat("x", 1<<20), longMessage(MarkdownStyle)} {
		got, err := MessageFit{Style: MarkdownStyle, MaxBytes: 4000, Notice: ShortenedIncident}.Fit(text, build)
		if err != nil {
			t.Fatal(err)
		}
		request, _ := build(got)
		if len(request) > 4000 || len(request) < 3000 || !strings.Contains(got, ShortenedIncident) {
			t.Errorf("%.12q: a request of %d bytes: %.80q", text, len(request), got)
		}
	}
}

// Slack sections hold the whole text, each within the limit, and a code
// block over two of them is code in both.
func TestSplitSlackKeepsEveryLine(t *testing.T) {
	text := longMessage(SlackStyle)
	for limit := 260; limit < 500; limit++ {
		var lines []string
		for _, part := range SplitSlack(text, limit) {
			if utf16Len(part) > limit || part == "" {
				t.Fatalf("limit %d: a part of %d characters", limit, utf16Len(part))
			}
			if bad := whole(SlackStyle, part); bad != "" {
				t.Fatalf("limit %d cuts %s in half:\n%s", limit, bad, part)
			}
			lines = append(lines, part)
		}
		if got := strings.Join(lines, "\n"); got != text {
			t.Fatalf("limit %d: the parts do not add up to the text:\n%s", limit, got)
		}
	}
	code := "Sample log:\n```\n" + strings.Repeat("a line of the log\n", 60) + "```\nAfter"
	parts := SplitSlack(code, 300)
	if len(parts) < 3 {
		t.Fatalf("%d parts", len(parts))
	}
	for i, part := range parts {
		if strings.Count(part, "```")%2 != 0 || utf16Len(part) > 300 {
			t.Errorf("part %d leaves its code block open or is too long:\n%s", i, part)
		}
	}
	if n := strings.Count(strings.Join(parts, "\n"), "a line of the log"); n != 60 {
		t.Errorf("%d of 60 log lines are left", n)
	}
	for limit := 60; limit < 120; limit++ {
		for _, part := range SplitSlack(strings.Repeat("run `kubectl get pods` now ", 40), limit) {
			if strings.Count(part, "`")%2 != 0 || utf16Len(part) > limit {
				t.Fatalf("limit %d leaves code open: %q", limit, part)
			}
		}
	}
	// Nothing to break at: it still ends, within the limit.
	for _, long := range []string{strings.Repeat("x", 2000), "https://a.example/" + strings.Repeat("y", 2000), "```\nhttps://a.example/" + strings.Repeat("z", 2000) + "\n```", strings.Repeat("🔥", 2000)} {
		for _, part := range SplitSlack(long, 300) {
			if utf16Len(part) > 300 || !utf8.ValidString(part) {
				t.Errorf("%.30q: a part of %d characters", long, utf16Len(part))
			}
		}
	}
	if got := SplitSlack("short", 300); len(got) != 1 || got[0] != "short" {
		t.Errorf("a short text became %q", got)
	}
}

// A shortened text without Markdown stays one: a Teams workflow gets the
// fields of the incident only with such a text.
func TestAPlainTextStaysPlain(t *testing.T) {
	filler := strings.Repeat("word ", 400)
	for _, text := range []string{"Checkout is down: " + filler + " Acknowledge: " + testAckURL, testAckURL + " " + filler, filler + "\nAcknowledge: " + testAckURL} {
		got, _ := MessageFit{Style: MarkdownStyle, MaxChars: 600, AckURL: testAckURL, Notice: ShortenedIncident}.Fit(text, nil)
		if ContainsMarkdownSyntax(got) || !strings.Contains(got, testAckURL) || !strings.Contains(got, ShortenedIncident) {
			t.Errorf("%.30q became Markdown or lost its link: %q", text, got)
		}
	}
	// The space around a message can be all that makes it Markdown.
	text := filler + "- " + strings.Repeat(" ", 2000)
	if got, _ := (MessageFit{Style: MarkdownStyle, MaxChars: 600, Notice: ShortenedIncident}).Fit(text, nil); !ContainsMarkdownSyntax(got) {
		t.Errorf("a Markdown text became plain: %q", got)
	}
}

// Four times the open tags take about four times the memory, not sixteen, and
// a message holds no more tags than its size allows.
func TestNestedTagsTakeLittleMemory(t *testing.T) {
	allocated := func(n int) uint64 {
		text := strings.Repeat("<b>", n)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		takeMessage(HTMLStyle, text, 1000, 0, math.MaxInt)
		runtime.ReadMemStats(&after)
		return after.TotalAlloc - before.TotalAlloc
	}
	allocated(10)
	if small, large := allocated(2000), allocated(8000); large > 6*small {
		t.Errorf("%d bytes, then %d for four times the tags", small, large)
	}
	for _, unit := range []string{"<b>", "<b>x", "<b></b>", `<a href="https://a.example">`} {
		text := "Down " + strings.Repeat(unit, 300000/len(unit))
		got, _ := MessageFit{Style: HTMLStyle, MaxChars: 4096, AckURL: testAckURL, Notice: ShortenedIncident}.Fit(text, nil)
		if len(got) > maxHTMLBytes || strings.Count(got, "<b>") != strings.Count(got, "</b>") || !strings.HasPrefix(got, "Down") || !strings.HasSuffix(got, ShortenedIncident) {
			t.Errorf("%q: %d bytes: %.40q", unit, len(got), got)
		}
	}
}

// Telegram reads four names and the numbers of characters; it shows every
// other reference as written, and counts it so.
func TestTelegramCountsAnUnknownReferenceInFull(t *testing.T) {
	for reference, want := range map[string]int{"&lt;": 1, "&gt;": 1, "&amp;": 1, "&quot;": 1, "&#34;": 1, "&#x1F525;": 2, "&nbsp;": 6, "&copy;": 6, "&apos;": 6, "&LT;": 4, "&#0;": 4, "&#99999999;": 11} {
		if got := messageLen(HTMLStyle, reference); got != want {
			t.Errorf("%s counts %d, want %d", reference, got, want)
		}
	}
	got, _ := MessageFit{Style: HTMLStyle, MaxChars: 4096, Notice: ShortenedIncident}.Fit(strings.Repeat("&nbsp;", 4000), nil)
	if len(got) > 4096 || strings.Contains(strings.ReplaceAll(got, "&nbsp;", ""), "&") {
		t.Errorf("%d characters", len(got))
	}
}

// Shortening builds a few requests, however long the text is.
func TestShorteningBuildsFewRequests(t *testing.T) {
	for _, size := range []int{30 << 10, 1 << 20, 4 << 20} {
		builds, bytes := 0, 0
		build := func(s string) ([]byte, error) {
			builds, bytes = builds+1, bytes+len(s)
			return json.Marshal(ConvertMarkdownToAdaptiveCard(s))
		}
		got, err := MessageFit{Style: MarkdownStyle, MaxBytes: 27 << 10, AckURL: testAckURL, Notice: ShortenedIncident}.Fit("**a**"+strings.Repeat("- line\n", size/7)+testAckURL, build)
		if err != nil || !strings.Contains(got, testAckURL) {
			t.Fatalf("%v: %.80q", err, got)
		}
		if builds > 10 || bytes > 200<<10 {
			t.Errorf("%d bytes of text: %d requests of %d bytes together", size, builds, bytes)
		}
	}
}

// A card is made without compiling an expression for each of its lines.
func TestACardTakesFewAllocationsPerLine(t *testing.T) {
	const lines = 1000
	text := "**a**\n" + strings.Repeat("line\n", lines)
	if n := testing.AllocsPerRun(5, func() { ConvertMarkdownToAdaptiveCard(text) }) / lines; n > 12 {
		t.Errorf("%.0f allocations for each line", n)
	}
}

// The size of a field is the length of its JSON, measured without a copy.
func TestJSONSizeIsTheLengthOfTheJSON(t *testing.T) {
	var all strings.Builder
	for r := rune(0); r < 0x3000; r++ {
		all.WriteRune(r)
	}
	var none []interface{}
	for _, value := range []interface{}{
		all.String(), "\xff\xfea\xf0\x9f", "\uFFFD", "🔥", "", nil, true, 1.5, 7, json.Number("12"), none, []interface{}{}, []interface{}{"a", nil, 1},
		[]string{"<", "b"}, []string(nil), map[string]interface{}{}, map[string]interface{}{"a<": []interface{}{map[string]interface{}{"b": "c"}}, "d": nil}, map[string]interface{}(nil),
		[]map[string]string{{"url": "https://a.example/?a=1&b=2"}},
	} {
		want, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := jsonSize(value); err != nil || got != len(want) {
			t.Errorf("%.40q: %d, want %d (%v)", value, got, len(want), err)
		}
	}
	large := map[string]interface{}{"a": strings.Repeat("<", 1<<20)}
	if n := testing.AllocsPerRun(5, func() { _, _ = jsonSize(large) }); n > 0 {
		t.Errorf("%.0f allocations", n)
	}
}

// Wherever a rendered text ends, the message made of it holds no half tag, link
// or character reference and no open markup, says once that it is short, and
// has its link once.
func TestCutOffIsWholeWhereverTheTextEnds(t *testing.T) {
	texts := map[MessageStyle]string{
		HTMLStyle:     `<b>Down &amp; <i>out</i></b> é <a href="https://a.example/?a=1&amp;b=2">the graph</a> <pre>x &lt; y</pre> <a href="` + html.EscapeString(testAckURL) + `">Acknowledge</a> end`,
		SlackStyle:    "*Down* &amp; é <https://a.example/?a=1|the graph> `code` ```x &lt; y``` <" + SlackURL(testAckURL) + "|Acknowledge> end",
		MarkdownStyle: "**Down** é [the graph](https://a.example/?a=1) `code` **b** [Acknowledge](" + MarkdownURL(testAckURL) + ") end",
		PlainStyle:    "Down & out < é https://a.example " + testAckURL + " end",
	}
	reference := regexp.MustCompile(`&[a-z]*;?`)
	for style, text := range texts {
		fit := MessageFit{Style: style, AckURL: testAckURL, Notice: ShortenedIncident}
		for size := range len(text) + 1 {
			start := WholeStart(style, text[:size])
			if start == "" {
				if !blank(style, text[:size]) && size > len("<b>") {
					t.Errorf("%d: nothing is left of %q", size, text[:size])
				}
				continue
			}
			got := fit.CutOff(start, false, true)
			head, tail, _ := strings.Cut(got, ShortenedIncident)
			if !utf8.ValidString(got) || strings.Contains(tail, ShortenedIncident) {
				t.Errorf("%d: %q", size, got)
			}
			if style == PlainStyle {
				continue
			}
			if strings.Count(got, "<") != strings.Count(got, ">") {
				t.Errorf("%d: a half tag in %q", size, head)
			}
			if n, closing, _ := takeMessage(style, got, math.MaxInt, math.MaxInt, math.MaxInt); n != len(got) || closing != "" {
				t.Errorf("%d: open markup in %q", size, got)
			}
			if style == MarkdownStyle && strings.Count(got, "](") != strings.Count(got, ")") {
				t.Errorf("%d: a half link in %q", size, head)
			}
			for _, m := range reference.FindAllString(head, -1) {
				if style != MarkdownStyle && !strings.HasSuffix(m, ";") {
					t.Errorf("%d: a half reference in %q", size, head)
				}
			}
			if links := strings.Count(html.UnescapeString(got), testAckURL); links != 1 {
				t.Errorf("%d: %d links in %q", size, links, got)
			}
		}
	}
	// Space, or tags with nothing in them, is no message.
	if got := WholeStart(HTMLStyle, "<b> \n</b><i>"); got != "" {
		t.Errorf("%q", got)
	}
}

// A message that already ends with the notice and the facts has them once when it
// is cut again.
func TestAShortenedMessageCutAgainSaysItOnce(t *testing.T) {
	for _, style := range []MessageStyle{HTMLStyle, SlackStyle, MarkdownStyle, PlainStyle} {
		fit := MessageFit{Style: style, MaxChars: 1000, AckURL: testAckURL, Notice: ShortenedIncident, Facts: "Status: Firing\nService: checkout"}
		for size := 700; size < 1100; size++ {
			got, err := fit.Fit(fit.CutOff(strings.Repeat("a", size), false, true), nil)
			if err != nil || strings.Count(got, ShortenedIncident) != 1 || strings.Count(got, fit.Facts) != 1 || strings.Count(html.UnescapeString(got), testAckURL) != 1 || over(style, got, 1000) {
				t.Fatalf("%d, %d: %v %q", style, size, err, got[max(0, len(got)-400):])
			}
		}
	}
}
