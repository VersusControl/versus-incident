package finops

import (
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/finops/narrative"
)

// A report row and the sentence under it never show two unexplained
// amounts for one increase. The NAT line's step here raises its unit price
// as well as its use, so the line's change splits into a "used more" row and
// a "price changed" row, each a part of the increase the sentence states.
// Every row's own amount appears in its sentence, and a row that is the
// whole increase shows that one figure only.
func TestReportRowAmountAppearsInItsSentence(t *testing.T) {
	src, cfg := natStory()
	for i := range src.lines {
		l := &src.lines[i]
		if l.UsageType == "USE1-NatGateway-Bytes" && !l.Day.Before(MustDate("2026-10-09")) && l.QuantityMicros > 0 {
			l.QuantityMicros /= 2
		}
	}
	svc := syncedService(t, src, cfg)
	rep, err := svc.Report(t.Context(), october)
	if err != nil {
		t.Fatal(err)
	}
	withSentence := 0
	for _, row := range rep.Bridge.Rows {
		if row.Sentence == "" {
			continue
		}
		withSentence++
		amount := narrative.Money(absMicros(row.Amount), rep.Currency)
		if !strings.Contains(row.Sentence, amount) {
			t.Errorf("%s row %s: sentence %q does not state the row's %s", row.Cause, row.Label, row.Sentence, amount)
		}
	}
	if withSentence == 0 {
		t.Fatalf("no report row carries a sentence: %+v", rep.Bridge.Rows)
	}

	// A row that is the whole increase shows that one figure only. October
	// has a day more than September, so one more $20 September day makes
	// the NAT row's change against September equal the increase's own.
	src, cfg = natStory()
	for _, l := range src.lines {
		if l.UsageType == "USE1-NatGateway-Bytes" && l.Day == MustDate("2026-09-30") {
			src.lines = append(src.lines, l)
			break
		}
	}
	svc = syncedService(t, src, cfg)
	rep, err = svc.Report(t.Context(), october)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rep.Bridge.Rows {
		if row.Sentence == "" {
			continue
		}
		if strings.Contains(row.Sentence, "This row:") || strings.Count(row.Sentence, narrative.Money(row.Amount, rep.Currency)) != 1 {
			t.Fatalf("the whole increase in one row shows one figure: %s %q", narrative.Money(row.Amount, rep.Currency), row.Sentence)
		}
	}
}

// Every row linked to an open increase carries that increase's sentence,
// wherever it falls in the order: the databases row is fourth here, after a
// one-time support fee and the two NAT rows.
func TestEveryIncreaseRowCarriesItsSentence(t *testing.T) {
	src, cfg := natStory()
	for i := range src.lines {
		l := &src.lines[i]
		if l.UsageType == "USE1-NatGateway-Bytes" && !l.Day.Before(MustDate("2026-10-09")) && l.QuantityMicros > 0 {
			l.QuantityMicros /= 2
		}
	}
	rep, err := syncedService(t, src, cfg).Report(t.Context(), october)
	if err != nil {
		t.Fatal(err)
	}
	linked := 0
	for i, row := range rep.Bridge.Rows {
		if row.IncreaseID == "" {
			continue
		}
		linked++
		if row.Sentence == "" {
			t.Errorf("row %d %q is linked to increase %s but has no sentence", i, row.Label, row.IncreaseID)
		}
	}
	if linked < 3 {
		t.Fatalf("expected at least three rows linked to increases, got %d", linked)
	}
}
