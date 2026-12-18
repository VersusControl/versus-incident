package finops

import (
	"encoding/json"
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
		if text := row.Sentence + " " + row.RowNote; !strings.Contains(text, amount) {
			t.Errorf("%s row %s: sentence %q and note %q do not state the row's %s", row.Cause, row.Label, row.Sentence, row.RowNote, amount)
		}
		// The note is its own field, never part of the sentence.
		if strings.Contains(row.Sentence, "This row:") {
			t.Errorf("%s row %s: sentence carries the row note: %q", row.Cause, row.Label, row.Sentence)
		}
		if row.RowNote != "" && !strings.HasPrefix(row.RowNote, "This row: ") {
			t.Errorf("%s row %s: row note %q", row.Cause, row.Label, row.RowNote)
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
		if row.RowNote != "" || strings.Contains(row.Sentence, "This row:") || strings.Count(row.Sentence, narrative.Money(row.Amount, rep.Currency)) != 1 {
			t.Fatalf("the whole increase in one row shows one figure: %s %q note %q", narrative.Money(row.Amount, rep.Currency), row.Sentence, row.RowNote)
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

// A report frozen before rows carried a short label and a row note reads
// back as it was stored: no short_label or row_note keys, and the note still
// at the end of the sentence, so the page falls back to the full label and
// splits the note out itself.
func TestFrozenReportWithoutShortLabelOrRowNoteReadsAsStored(t *testing.T) {
	src, cfg := natStory()
	st := newMemStore()
	frozen, err := NewService(src, st, cfg).FreezeReport(t.Context(), "2026-10", "admin")
	if err != nil || frozen.Frozen == nil {
		t.Fatalf("freeze: %v", err)
	}
	stored := st.reports["2026-10"]
	if len(stored.Bridge.Rows) == 0 {
		t.Fatal("the story must freeze a bridge row")
	}
	for i := range stored.Bridge.Rows {
		stored.Bridge.Rows[i].ShortLabel, stored.Bridge.Rows[i].RowNote = "", ""
	}
	const noted = 0
	stored.Bridge.Rows[noted].Sentence = "Network traffic (NAT) went up $1,495 in October. This row: $1,515 against September, from more use."
	if stored.Bridge.Other != nil {
		stored.Bridge.Other.ShortLabel = ""
	}
	st.reports["2026-10"] = stored

	got, err := NewService(src, st, cfg).Report(t.Context(), october)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(got.Bridge)
	for _, key := range []string{`"short_label"`, `"row_note"`} {
		if strings.Contains(string(raw), key) {
			t.Fatalf("an older frozen report gained %s: %s", key, raw)
		}
	}
	if s := got.Bridge.Rows[noted].Sentence; s != stored.Bridge.Rows[noted].Sentence || !strings.Contains(s, " This row: ") {
		t.Fatalf("older frozen sentence changed: %q", s)
	}
}

// A line whose use grew while its unit price fell splits into a "used more"
// row, which the increase explains, and a "price went down" row on the same
// service. The decrease row gets its own sentence stating its own figure,
// never the increase's "went up" sentence, and carries none of the
// increase's status or cause on the FinOps page.
func TestDecreaseRowBesideAnIncreaseGetsItsOwnSentence(t *testing.T) {
	src, cfg := natStory()
	for i := range src.lines {
		l := &src.lines[i]
		if l.UsageType == "USE1-NatGateway-Bytes" && !l.Day.Before(MustDate("2026-10-09")) && l.QuantityMicros > 0 {
			l.QuantityMicros *= 8
		}
	}
	svc := syncedService(t, src, cfg)
	rep, err := svc.Report(t.Context(), october)
	if err != nil {
		t.Fatal(err)
	}
	var up, down *BridgeRow
	for i := range rep.Bridge.Rows {
		row := &rep.Bridge.Rows[i]
		if row.Service != "network.nat" {
			continue
		}
		switch {
		case row.Amount > 0 && row.IncreaseID != "":
			up = row
		case row.Amount < 0 && row.Cause == CausePriceChange:
			down = row
		}
	}
	if up == nil || down == nil {
		t.Fatalf("fixture: want a NAT row linked to the increase and a NAT price-down row: %+v", rep.Bridge.Rows)
	}
	if !strings.Contains(up.Sentence, "went up") {
		t.Fatalf("the increase row lost its sentence: %q", up.Sentence)
	}
	amount := narrative.RowMoney(absMicros(down.Amount), rep.Currency)
	want := "Network traffic (NAT) in Production cost " + amount + " less than in September, from a lower unit price."
	if down.Sentence != want || down.RowNote != "" {
		t.Errorf("price-down row: sentence %q, note %q; want %q and no note (the increase row says %q)", down.Sentence, down.RowNote, want, up.Sentence)
	}
	if down.IncreaseID != "" || down.Status != "" || down.Why != nil {
		t.Errorf("price-down row carries the increase: id %q status %q why %+v", down.IncreaseID, down.Status, down.Why)
	}

	page, err := svc.Drivers(t.Context(), october)
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range page.Rows {
		if row.Service == "network.nat" && row.Amount < 0 && (row.IncreaseID != "" || row.Status != "" || row.Why != nil) {
			t.Errorf("FinOps page price-down row carries the increase: id %q status %q why %+v", row.IncreaseID, row.Status, row.Why)
		}
	}
}
