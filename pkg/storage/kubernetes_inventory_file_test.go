package storage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func newInventoryFileStore(t *testing.T) (*fileProvider, KubernetesInventoryScope, string) {
	t.Helper()
	dir := t.TempDir()
	provider, err := NewFile(FileOptions{DataDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	file := provider.(*fileProvider)
	raw, err := json.Marshal(struct {
		Owner   string
		Expires time.Time
	}{"owner", time.Now().Add(time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	if err := file.WriteBlob("kubernetes/inventory-lease/cluster", raw); err != nil {
		t.Fatal(err)
	}
	return file, KubernetesInventoryScope{OrgID: "default", ClusterID: "cluster"}, dir
}

func publishInventoryFile(t *testing.T, store *fileProvider, scope KubernetesInventoryScope, base int64, rows ...KubernetesInventoryRow) (int64, error) {
	t.Helper()
	return store.PublishKubernetesInventory(context.Background(), KubernetesInventoryPublish{
		Scope: scope, LeaseKey: "kubernetes/inventory-lease/cluster", Owner: "owner", BaseSeq: base,
		Revision: "r" + strconv.FormatInt(base+1, 10), Header: []byte(`{}`), Rows: rows, TombstoneAge: time.Hour,
	})
}

// The head check a worker makes every second reads only the small head file,
// never the image with every row.
func TestFileInventoryHeadDoesNotReadTheImage(t *testing.T) {
	store, scope, _ := newInventoryFileStore(t)
	rows := make([]KubernetesInventoryRow, 0, 500)
	for i := range 500 {
		rows = append(rows, KubernetesInventoryRow{Key: strconv.Itoa(i), Data: []byte(`{"name":"pod-` + strconv.Itoa(i) + `"}`)})
	}
	if _, err := publishInventoryFile(t, store, scope, 0, rows...); err != nil {
		t.Fatal(err)
	}
	before := store.inventoryImageReads.Load()
	for range 3 {
		head, found, err := store.KubernetesInventoryHead(context.Background(), scope)
		if err != nil || !found || head.Seq != 1 || head.Revision != "r1" || head.Header != nil {
			t.Fatalf("head = %+v found=%v err=%v", head, found, err)
		}
	}
	if reads := store.inventoryImageReads.Load() - before; reads != 0 {
		t.Fatalf("the head check read the whole image %d times", reads)
	}
	if _, _, err := store.ReadKubernetesInventory(context.Background(), scope, 0); err != nil {
		t.Fatal(err)
	}
	if reads := store.inventoryImageReads.Load() - before; reads != 1 {
		t.Fatalf("a full read read the image %d times, want once", reads)
	}
}

// Rows that hold JSON are written as JSON, not base64; other bytes survive.
func TestFileInventoryKeepsRowsAsRawJSON(t *testing.T) {
	store, scope, dir := newInventoryFileStore(t)
	if _, err := publishInventoryFile(t, store, scope, 0,
		KubernetesInventoryRow{Key: "json", Data: []byte(`{"name":"pod"}`)},
		KubernetesInventoryRow{Key: "bytes", Data: []byte{0xff, 0x00}},
		KubernetesInventoryRow{Key: "empty", Data: []byte{}},
		KubernetesInventoryRow{Key: "null", Data: []byte(`null`)},
		// Valid JSON that the encoder would rewrite: it must come back as is.
		KubernetesInventoryRow{Key: "spaced", Data: []byte(`{"a": "<b>", "c":1}`)},
	); err != nil {
		t.Fatal(err)
	}
	if _, err := publishInventoryFile(t, store, scope, 1, KubernetesInventoryRow{Key: "null"}); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, kubernetesInventoryName(scope)+".json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"JSON":{"name":"pod"}`)) {
		t.Fatalf("a JSON row is not stored as JSON: %s", raw)
	}
	read, _, err := store.ReadKubernetesInventory(context.Background(), scope, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(read.Rows) != 1 || read.Rows[0].Key != "null" || read.Rows[0].Data != nil {
		t.Fatalf("removed row read back as %+v", read.Rows)
	}
	full, _, err := store.ReadKubernetesInventory(context.Background(), scope, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]byte{"bytes": {0xff, 0x00}, "empty": {}, "json": []byte(`{"name":"pod"}`), "spaced": []byte(`{"a": "<b>", "c":1}`)}
	if len(full.Rows) != len(want) {
		t.Fatalf("full read rows = %+v", full.Rows)
	}
	for _, row := range full.Rows {
		if row.Data == nil || !bytes.Equal(row.Data, want[row.Key]) {
			t.Fatalf("row %q read back as %q", row.Key, row.Data)
		}
	}
}

// A crash after the image is renamed into place and before the head is
// leaves the head behind the image, never ahead: a publish diffed against
// the old head is told the base moved, and the next publish on the image's
// own head brings the head file up to date.
func TestFileInventoryHeadBehindTheImageAfterACrash(t *testing.T) {
	store, scope, dir := newInventoryFileStore(t)
	if _, err := publishInventoryFile(t, store, scope, 0, KubernetesInventoryRow{Key: "a", Data: []byte(`1`)}); err != nil {
		t.Fatal(err)
	}
	headPath := filepath.Join(dir, kubernetesInventoryHeadName(scope)+".json")
	stale, err := os.ReadFile(headPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := publishInventoryFile(t, store, scope, 1, KubernetesInventoryRow{Key: "a", Data: []byte(`2`)}); err != nil {
		t.Fatal(err)
	}
	// The second publish's head file never landed.
	if err := os.WriteFile(headPath, stale, 0o600); err != nil {
		t.Fatal(err)
	}
	head, _, err := store.KubernetesInventoryHead(context.Background(), scope)
	if err != nil || head.Seq != 1 {
		t.Fatalf("head after the crash = %+v %v", head, err)
	}
	read, _, err := store.ReadKubernetesInventory(context.Background(), scope, 0)
	if err != nil || read.Head.Seq != 2 || string(read.Rows[0].Data) != "2" {
		t.Fatalf("image after the crash = %+v %v", read, err)
	}
	if _, err := publishInventoryFile(t, store, scope, 1, KubernetesInventoryRow{Key: "a", Data: []byte(`stale`)}); !errors.Is(err, ErrKubernetesInventoryBaseMoved) {
		t.Fatalf("a publish on the stale head: %v", err)
	}
	if _, err := publishInventoryFile(t, store, scope, 2, KubernetesInventoryRow{Key: "a", Data: []byte(`3`)}); err != nil {
		t.Fatal(err)
	}
	if head, _, err := store.KubernetesInventoryHead(context.Background(), scope); err != nil || head.Seq != 3 {
		t.Fatalf("head after the next publish = %+v %v", head, err)
	}
}

// A head file that is missing, as before the first head write landed, is
// answered from the image.
func TestFileInventoryHeadFallsBackToTheImage(t *testing.T) {
	store, scope, dir := newInventoryFileStore(t)
	if _, err := publishInventoryFile(t, store, scope, 0, KubernetesInventoryRow{Key: "a", Data: []byte(`1`)}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, kubernetesInventoryHeadName(scope)+".json")); err != nil {
		t.Fatal(err)
	}
	head, found, err := store.KubernetesInventoryHead(context.Background(), scope)
	if err != nil || !found || head.Seq != 1 || head.Revision != "r1" || head.Header != nil {
		t.Fatalf("head without its file = %+v found=%v err=%v", head, found, err)
	}
	if _, found, err := store.KubernetesInventoryHead(context.Background(), KubernetesInventoryScope{OrgID: "default", ClusterID: "never-published"}); found || err != nil {
		t.Fatalf("a cluster never published: found=%v err=%v", found, err)
	}
}
