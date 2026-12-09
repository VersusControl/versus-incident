import { describe, expect, it } from "vitest";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";
import path from "node:path";

// Non-text marks that must clear 3:1 on a dark surface keep the brighter
// blue (accent-bright) now that the primary fill is the darker blue: the
// sidebar's active edge bar and the Kubernetes card top rails.
const here = path.dirname(fileURLToPath(import.meta.url));
const read = (rel: string) => readFileSync(path.resolve(here, rel), "utf8");

describe("bright blue for edge bars and rails", () => {
  it("draws the sidebar's active edge bar in accent-bright", () => {
    expect(read("../components/Sidebar.tsx")).toContain('isActive ? "bg-accent-bright" : "bg-transparent"');
  });

  it("draws the Kubernetes card rails in accent-bright", () => {
    expect(read("../pages/KubernetesExplorerViews.tsx")).toContain('rail: "from-accent-bright/80"');
    expect(read("../pages/KubernetesPage.tsx")).toContain("bg-gradient-to-r from-accent-bright/80 to-transparent");
    // The Cluster health card rail.
    expect(read("../pages/KubernetesPage.tsx")).toContain("h-0.5 bg-gradient-to-r from-accent-bright via-accent-bright/40 to-transparent");
    for (const file of ["../pages/KubernetesExplorerViews.tsx", "../pages/KubernetesPage.tsx", "../components/Sidebar.tsx"]) {
      expect(read(file)).not.toMatch(/from-accent\/\d+|via-accent\/\d+|isActive \? "bg-accent"/);
    }
  });

  it("leaves no card rail on the darker blue anywhere in the app", () => {
    // A rail is the h-0.5 top strip of a card; progress meters (h-1, h-2) and
    // timeline buckets stay on the primary blue by design.
    const rails = [
      "../pages/KubernetesPage.tsx",
      "../pages/KubernetesExplorerViews.tsx",
      "../components/settings/SettingsCard.tsx",
    ];
    for (const file of rails) {
      for (const line of read(file).split("\n").filter((l) => l.includes("h-0.5 bg-gradient-to-r"))) {
        expect(line).not.toMatch(/(from|via)-accent(\/\d+)?(?![-\w])/);
      }
    }
  });
});
