package storage

import (
	"context"
	"errors"
	"testing"
	"time"
)

// offerCapture commits a capture to the scope. Whether it was saved or
// answered as saved shows in the checkpoint afterwards.
func offerCapture(p *postgresProvider, scope EvidenceScope, batch EvidenceBatch) error {
	return p.CommitEvidence(context.Background(), scope, batch)
}

// A capture is answered as saved, without a save transaction, only when this
// scope saved it in the generation it was captured for. The same capture id
// saved by another scope, or saved before the scope's history was deleted,
// is saved again, and a capture for a generation the scope has not reached
// is refused, not skipped. With a deletion racing the offer, a capture that
// was never saved is never answered as saved, and a producer that lost its
// lease is refused even for a capture saved before.
func TestPostgresSavedCaptureCheckNeverSkipsAnUnsavedCapture(t *testing.T) {
	p := worstCaseProvider(t, worstCaseDatabase(t), PostgresOptions{})
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Microsecond)
	scope := EvidenceScope{OrgID: "default", ClusterID: "saved-check", ClusterUID: "physical"}
	other := EvidenceScope{OrgID: "default", ClusterID: "saved-check-other", ClusterUID: "physical"}
	checkpoint := func(scope EvidenceScope) EvidenceCheckpoint {
		t.Helper()
		cp, err := p.EvidenceCheckpoint(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		return cp
	}
	first := func(scope EvidenceScope, generation uint64) EvidenceBatch {
		return issueCapture(t, "c0", "", generation, start, 1, steadyIssues)
	}

	if err := offerCapture(p, scope, first(scope, checkpoint(scope).Generation)); err != nil || checkpoint(scope).ID != "c0" {
		t.Fatalf("first save: %v", err)
	}
	// The same capture id in another scope is that scope's own first capture.
	if err := offerCapture(p, other, first(other, checkpoint(other).Generation)); err != nil {
		t.Fatalf("another scope's capture with a saved id: %v; want it saved", err)
	}
	if checkpoint(other).ID != "c0" {
		t.Fatal("another scope's capture with a saved id was not saved")
	}
	// A capture for the generation after a deletion, offered before the
	// deletion happened, is refused.
	generation := checkpoint(scope).Generation
	if err := offerCapture(p, scope, first(scope, generation+1)); !errors.Is(err, ErrEvidenceConflict) {
		t.Fatalf("a capture for a later generation answered %v, want a conflict", err)
	}
	// After the deletion it is saved, though a capture of that id was saved
	// before.
	if err := p.DeleteEvidence(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	if err := offerCapture(p, scope, first(scope, generation+1)); err != nil {
		t.Fatalf("the first capture after a deletion: %v; want it saved", err)
	}
	if cp := checkpoint(scope); cp.ID != "c0" || cp.Generation != generation+1 {
		t.Fatalf("after the deletion the checkpoint is %q in generation %d, want c0 in %d", cp.ID, cp.Generation, generation+1)
	}

	// Deletions race the offer of the next generation's first capture, whose
	// id was saved in the generation being deleted.
	for round := range 20 {
		generation := checkpoint(scope).Generation
		if checkpoint(scope).ID != "c0" {
			if err := offerCapture(p, scope, first(scope, generation)); err != nil {
				t.Fatalf("round %d: saving c0: %v", round, err)
			}
		}
		deleted := make(chan error, 1)
		go func() { deleted <- p.DeleteEvidence(context.Background(), scope) }()
		err := offerCapture(p, scope, first(scope, generation+1))
		if derr := waitFor(t, deleted, "the racing deletion"); derr != nil {
			t.Fatal(derr)
		}
		if err != nil && !errors.Is(err, ErrEvidenceConflict) {
			t.Fatalf("round %d: %v", round, err)
		}
		// Answered as saved, the capture must be the checkpoint of the
		// generation it was captured for: nothing else can have saved it.
		if err == nil {
			if cp := checkpoint(scope); cp.ID != "c0" || cp.Generation != generation+1 {
				t.Fatalf("round %d: a capture of a generation never saved was answered as saved: the checkpoint is %q in generation %d", round, cp.ID, cp.Generation)
			}
		}
	}
	// A saved capture offered again by a producer that no longer holds the
	// lease is refused, not answered as saved.
	if checkpoint(scope).ID != "c0" {
		if err := offerCapture(p, scope, first(scope, checkpoint(scope).Generation)); err != nil {
			t.Fatal(err)
		}
	}
	leaseKey := "kubernetes/inventory/saved-check"
	if err := p.WriteBlob(leaseKey, mustHistoryLease(t, "replica-b", time.Now().Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	refused := first(scope, checkpoint(scope).Generation)
	refused.GuardKey, refused.GuardOwner = leaseKey, "replica-a"
	if err := offerCapture(p, scope, refused); !errors.Is(err, ErrEvidenceConflict) {
		t.Fatalf("a saved capture offered by a producer without the lease answered %v, want a conflict", err)
	}
}
