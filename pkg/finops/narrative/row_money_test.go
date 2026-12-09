package narrative

import "testing"

// The same rows are built in ui/src/lib/finops.test.ts ("fmtMoney row
// table shared with the server"), so a report row's figure prints here as
// the page prints it.
func TestRowMoneyMatchesThePage(t *testing.T) {
	for _, c := range []struct {
		micros int64
		want   string
	}{
		{0, "$0"},
		{4_000_000, "$4"},
		{4_001_000, "$4.00"},
		{4_500_000, "$4.50"},
		{8_160_000, "$8.16"},
		{9_990_000, "$9.99"},
		{9_999_000, "$10.00"},
		{10_000_000, "$10"},
		{10_500_000, "$11"},
		{45_500_000, "$46"},
		{81_600_000, "$82"},
		{1_234_567_000_000, "$1,234,567"},
		{-4_500_000, "−$4.50"},
		{-9_999_000, "−$10.00"},
		{-10_500_000, "−$11"},
		{-300_000_000, "−$300"},
	} {
		if got := RowMoney(c.micros, "USD"); got != c.want {
			t.Errorf("RowMoney(%d) = %q, want %q", c.micros, got, c.want)
		}
	}
}
