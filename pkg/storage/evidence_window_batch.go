package storage

import (
	"context"
	"fmt"
)

// EvidenceWindowReader answers the first pages of several history reads of
// one scope at once, each as QueryEvidence answers it. An error that concerns
// one read is returned at its position; an error of the whole read is
// returned at every position.
type EvidenceWindowReader interface {
	QueryEvidenceWindows(context.Context, EvidenceScope, []EvidenceQuery) ([]EvidencePage, []error)
}

// evidenceWindowBatchable reports whether a read can share one statement with
// others: a first page of changes without totals, gaps kept apart, in event
// order.
func evidenceWindowBatchable(q EvidenceQuery) bool {
	return q.Type == "change" && q.GapsApart && q.ItemsOnly && q.Cursor == "" && !q.ByObservation && !q.PointInTime && !q.Lookup && q.Projection == nil && q.OccurrenceID == "" && q.Center.IsZero()
}

// QueryEvidenceWindows reads the first page of every query. A store that reads
// them together does so in one read; any other store is asked once per query.
// Either way page i and error i belong to queries[i].
func QueryEvidenceWindows(ctx context.Context, store EvidenceStore, scope EvidenceScope, queries []EvidenceQuery) ([]EvidencePage, []error) {
	if reader, ok := store.(EvidenceWindowReader); ok {
		return reader.QueryEvidenceWindows(ctx, scope, queries)
	}
	return queryEvidenceOneByOne(ctx, store, scope, queries)
}

func queryEvidenceOneByOne(ctx context.Context, store EvidenceStore, scope EvidenceScope, queries []EvidenceQuery) ([]EvidencePage, []error) {
	pages, failures := make([]EvidencePage, len(queries)), make([]error, len(queries))
	for i, query := range queries {
		pages[i], failures[i] = store.QueryEvidence(ctx, scope, query)
	}
	return pages, failures
}

// evidenceWindowGroup is the key of queries that share one authority
// condition, so their candidates can be read by one statement.
func evidenceWindowGroup(q EvidenceQuery) string {
	return fmt.Sprint(q.EnforceAuthority, q.Authorities, q.AllowedKinds)
}
