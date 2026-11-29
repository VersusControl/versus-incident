package kubernetes

import (
	"os"
	"testing"
	"time"

	kubeindex "github.com/VersusControl/versus-incident/pkg/kubernetes/index"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/google/uuid"
)

// scaleObjects is the size of the largest cluster the store is sized for.
const scaleObjects = 50000

// TestInventoryFirstPublishOfFiftyThousandObjects publishes a 50,000-pod
// cluster into empty tables, the first sync after an upgrade, and reads it
// back. Every object must land in the one transaction and read back whole.
// It logs how long the publish and the full read took; the times are a
// measurement, not a pass condition.
func TestInventoryFirstPublishOfFiftyThousandObjects(t *testing.T) {
	if testing.Short() {
		t.Skip("publishes 50,000 objects into a real Postgres")
	}
	dsn := os.Getenv("TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("TEST_POSTGRES_DSN not set")
	}
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	scope := Scope{OrgID: "default", ClusterID: "scale-" + uuid.NewString(), CredentialID: "credential"}
	observed := time.Now().UTC().Truncate(time.Microsecond)
	records := make([]kubeindex.Record, 0, scaleObjects)
	for i := range scaleObjects {
		records = append(records, walPod(i, 0))
	}
	kinds := map[string]kubeindex.KindStatus{}
	for kind := range indexedResourceIDs {
		kinds[kind] = kubeindex.KindStatus{State: "ready", ObservedAt: observed, CompletedAt: observed, LastAttemptAt: observed}
	}
	kinds["Pod"] = kubeindex.KindStatus{State: "ready", ObservedAt: observed, CompletedAt: observed, LastAttemptAt: observed, Records: scaleObjects}
	generation := inventoryGeneration{View: kubeindex.Snapshot{Records: records, Kinds: kinds}}
	raw, err := encodeInventoryGeneration(&generation)
	if err != nil {
		t.Fatal(err)
	}
	bytes := len(raw.header)
	for _, data := range raw.rows {
		bytes += len(data)
	}

	owner := NewService(nil, scope, 0)
	owner.SetChangeStorage(provider)
	ownerCache(owner)
	lease, owned, err := owner.claimInventory(t.Context(), provider, "owner")
	if err != nil || !owned {
		t.Fatalf("claim: owned=%v err=%v", owned, err)
	}
	started := time.Now()
	if err := lease.publish(t.Context(), owner, &generation); err != nil {
		t.Fatalf("first publish of %d objects: %v", scaleObjects, err)
	}
	published := time.Since(started)

	started = time.Now()
	read, head, err := readInventoryGeneration(provider, scope, "")
	readTime := time.Since(started)
	if err != nil || head.Seq != 1 || head.Revision != generation.Revision {
		t.Fatalf("full read: head=%+v err=%v", head, err)
	}
	if len(read.View.Records) != scaleObjects {
		t.Fatalf("the full read holds %d of %d records", len(read.View.Records), scaleObjects)
	}
	stored := storedInventory(t, provider, scope)
	objects := 0
	for _, row := range stored.Rows {
		if row.Part != inventoryPartSection {
			objects++
		}
	}
	if objects != scaleObjects {
		t.Fatalf("the store holds %d object rows for %d records", objects, scaleObjects)
	}
	t.Logf("first publish of %d objects (%d bytes of row JSON): %s; full read back: %s", scaleObjects, bytes, published.Round(time.Millisecond), readTime.Round(time.Millisecond))
}
