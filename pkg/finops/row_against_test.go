package finops

import "testing"

// A report row's note names its comparison exactly: the whole previous
// month by name, the same days of it in an open month, the year for the
// same month last year, and the 30-day comparisons as they are.
func TestRowAgainstNamesTheComparison(t *testing.T) {
	for _, c := range []struct {
		name, period, compare string
		lastComplete          Date
		want                  string
	}{
		{"whole previous month", "2026-10", ComparePrevPeriod, MustDate("2026-11-07"), "September"},
		{"month to date", "2026-12", ComparePrevPeriod, MustDate("2026-12-07"), "the same days of November"},
		{"same month last year", "2026-10", CompareLastYear, MustDate("2026-11-07"), "October 2025"},
		{"month to date last year", "2026-12", CompareLastYear, MustDate("2026-12-07"), "the same days of December 2025"},
		{"previous 30 days", PeriodLast30Days, ComparePrevPeriod, MustDate("2026-12-07"), "the previous 30 days"},
		{"30 days last year", PeriodLast30Days, CompareLastYear, MustDate("2026-12-07"), "the same 30 days last year"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, comp, err := ResolvePeriod(c.period, c.compare, c.lastComplete, MustDate("2024-01-01"))
			if err != nil {
				t.Fatal(err)
			}
			if got := rowAgainst(p, comp); got != c.want {
				t.Fatalf("rowAgainst = %q, want %q", got, c.want)
			}
		})
	}
}

// A row that went down always carries its note, even when its size prints
// like the increase's own figure, and the note says it went down.
func TestRowNoteForADecreaseSaysDown(t *testing.T) {
	got := rowNote(BridgeRow{Amount: -1_495_000_000, Cause: CauseRemovedResource}, 1_495_000_000, "September", "USD")
	if got != "This row: down $1,495 against September." {
		t.Fatalf("decrease row note %q", got)
	}
	if got := rowNote(BridgeRow{Amount: 1_495_000_000, Cause: CauseUsageUp}, 1_495_000_000, "September", "USD"); got != "" {
		t.Fatalf("a row that is the whole increase got a note %q", got)
	}
}

// A row and an increase of the same $45.50 print alike at the row's
// precision, so the sentence gets no note.
func TestRowNoteSkipsAnEqualAmountBetweenTenAndAHundred(t *testing.T) {
	if got := rowNote(BridgeRow{Amount: 45_500_000, Cause: CauseUsageUp}, 45_500_000, "September", "USD"); got != "" {
		t.Fatalf("equal $45.50 row and increase got a note %q", got)
	}
}
