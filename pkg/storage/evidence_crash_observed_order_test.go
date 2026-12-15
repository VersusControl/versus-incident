package storage

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"
)

// TestCrashHistoryPagesNewestObservedFirst stores one pod's crash history the
// way a crash-looping pod produces it: terminations observed minutes after
// they happened, waiting statuses observed when they happened, and several
// records observed in the same capture. Read by observation two at a time,
// every backend returns each record once, newest observed first with ties in
// descending identifier order, never in event-time order, across every page
// boundary.
func TestCrashHistoryPagesNewestObservedFirst(t *testing.T) {
	for _, backend := range []string{"memory", "file", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var provider Provider = NewMemory()
			var err error
			if backend == "file" {
				provider, err = NewFile(FileOptions{DataDir: t.TempDir()})
			}
			if backend == "postgres" {
				dsn := os.Getenv("TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("isolated Postgres required")
				}
				provider, err = NewPostgres(PostgresOptions{DSN: dsn})
			}
			if err != nil {
				t.Fatal(err)
			}
			defer provider.Close()
			store := provider.(EvidenceStore)
			now := time.Now().UTC().Truncate(time.Microsecond)
			scope := EvidenceScope{OrgID: "default", ClusterID: fmt.Sprint("crash-order-", time.Now().UnixNano()), ClusterUID: "physical"}
			type crash struct {
				id, reason      string
				event, observed time.Duration
			}
			// Event and observation offsets before now. Event-time order
			// interleaves the observation order, and three records share one
			// capture so a tie falls on a page boundary.
			crashes := []crash{
				{"a-error", "Error", -31 * time.Minute, -26 * time.Minute},
				{"b-status", "", -31 * time.Minute, -31 * time.Minute},
				{"c-backoff", "CrashLoopBackOff", -29 * time.Minute, -29 * time.Minute},
				{"d-error", "Error", -27 * time.Minute, -20 * time.Minute},
				{"e-status", "", -25 * time.Minute, -25 * time.Minute},
				{"f-backoff", "CrashLoopBackOff", -24 * time.Minute, -20 * time.Minute},
				{"g-error", "Error", -23 * time.Minute, -20 * time.Minute},
				{"h-status", "", -18 * time.Minute, -18 * time.Minute},
			}
			batch := EvidenceBatch{ID: "crashes", At: now, Epoch: "stable"}
			for _, c := range crashes {
				kind := "termination"
				if c.reason != "Error" {
					kind = "status"
				}
				payload, _ := json.Marshal(map[string]any{"id": c.id, "type": kind, "reason": c.reason, "at": now.Add(c.event), "observed_at": now.Add(c.observed)})
				batch.Records = append(batch.Records, EvidenceRecord{ID: "crash:" + c.id, Type: "crash", At: now.Add(c.event), ObservedAt: now.Add(c.observed),
					Namespace: "uat", Kind: "Deployment", AuthorizationKind: "Pod", UID: "pod", RootUID: "root", PodUID: "pod", Epoch: "stable", Payload: payload})
			}
			if err = store.CommitEvidence(t.Context(), scope, batch); err != nil {
				t.Fatal(err)
			}
			want := slices.Clone(batch.Records)
			slices.SortFunc(want, func(a, b EvidenceRecord) int {
				if order := b.ObservedAt.Compare(a.ObservedAt); order != 0 {
					return order
				}
				if a.ID > b.ID {
					return -1
				}
				return 1
			})
			query := EvidenceQuery{Since: now.Add(-time.Hour), Until: now, RootUID: "root", Type: "crash", ByObservation: true, GapsApart: true, Limit: 2}
			got := []string{}
			for pages := 0; ; pages++ {
				if pages > len(crashes) {
					t.Fatalf("paging did not end: %v", got)
				}
				page, err := store.QueryEvidence(t.Context(), scope, query)
				if err != nil {
					t.Fatal(err)
				}
				for _, record := range page.Items {
					var body struct {
						ObservedAt time.Time `json:"observed_at"`
					}
					if err = json.Unmarshal(record.Payload, &body); err != nil || !body.ObservedAt.Equal(record.ObservedAt) {
						t.Fatalf("%s payload observed_at %v differs from its stored observation %v (%v)", record.ID, body.ObservedAt, record.ObservedAt, err)
					}
					got = append(got, record.ID)
				}
				if page.Next == "" {
					break
				}
				query.Cursor = page.Next
			}
			ids := make([]string, len(want))
			for i, record := range want {
				ids[i] = record.ID
			}
			if !slices.Equal(got, ids) {
				t.Fatalf("crash pages out of observation order:\n got  %v\n want %v", got, ids)
			}
		})
	}
}
