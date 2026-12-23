package agent

import (
	"strconv"
	"strings"
	"testing"
)

func TestMiner_AddClusterPreservesLegacyPatternID(t *testing.T) {
	const legacyID = "p-2aae6c35c94f"
	m := NewMiner(0.4, 4, 100)
	m.AddCluster(legacyID, "hello world", 7)

	gotID, gotTemplate, isNew := m.Cluster("hello world")
	if isNew {
		t.Fatal("matching traffic created a new cluster for a restored legacy ID")
	}
	if gotID != legacyID {
		t.Fatalf("matching traffic returned ID %q, want restored legacy ID %q", gotID, legacyID)
	}
	if gotTemplate != "hello world" {
		t.Fatalf("matching traffic returned template %q, want %q", gotTemplate, "hello world")
	}
	clusters := m.Snapshot()
	if len(clusters) != 1 || clusters[0].ID != legacyID || clusters[0].Size != 8 {
		t.Fatalf("restored cluster changed after matching traffic: %+v", clusters)
	}
}

func TestMiner_ClustersSimilarMessages(t *testing.T) {
	m := NewMiner(0.4, 4, 100)

	id1, tmpl1, isNew1 := m.Cluster("connection refused to database server db-01 port 5432")
	if !isNew1 {
		t.Fatalf("first message should be new")
	}
	if id1 == "" || tmpl1 == "" {
		t.Fatalf("expected id+template, got %q %q", id1, tmpl1)
	}

	id2, _, isNew2 := m.Cluster("connection refused to database server db-02 port 5432")
	if isNew2 {
		t.Errorf("second similar message should NOT be a new cluster")
	}
	if id2 != id1 {
		t.Errorf("similar messages should share cluster id, got %s vs %s", id1, id2)
	}

	id3, _, _ := m.Cluster("connection refused to database server db-03 port 5432")
	if id3 != id1 {
		t.Errorf("third similar message should share cluster id, got %s vs %s", id1, id3)
	}

	// Wildly different message → new cluster
	id4, _, isNew4 := m.Cluster("user alice signed in successfully from web client")
	if !isNew4 || id4 == id1 {
		t.Errorf("dissimilar message should produce a new cluster")
	}
}

func TestMiner_TokenizeIgnoresRedactedAsVariable(t *testing.T) {
	m := NewMiner(0.4, 4, 100)
	id1, _, _ := m.Cluster("user <REDACTED:email> failed login from <REDACTED:ipv4>")
	id2, _, isNew := m.Cluster("user <REDACTED:email> failed login from <REDACTED:ipv4>")
	if isNew {
		t.Errorf("identical redacted messages must share a cluster")
	}
	if id1 != id2 {
		t.Errorf("expected same id, got %s vs %s", id1, id2)
	}
}

// TestMiner_Reset proves Reset forgets every learned cluster and the bucket

// tree, so a line the miner had already learned is re-discovered as new (isNew

// again) after the reset — mining truly restarts from scratch.

func TestMiner_Reset(t *testing.T) {
	m := NewMiner(0.4, 4, 100)
	msg := "connection refused to database server db-01 port 5432"

	if _, _, isNew := m.Cluster(msg); !isNew {
		t.Fatalf("first sighting should be new")
	}
	if _, _, isNew := m.Cluster(msg); isNew {
		t.Fatalf("second sighting should not be new before reset")
	}
	if n := len(m.Snapshot()); n != 1 {
		t.Fatalf("miner should hold 1 cluster before reset, got %d", n)
	}

	m.Reset()

	if n := len(m.Snapshot()); n != 0 {
		t.Fatalf("miner should hold 0 clusters after reset, got %d", n)
	}
	if _, _, isNew := m.Cluster(msg); !isNew {
		t.Fatalf("after reset the same line must be re-discovered as new")
	}
}

// TestIsVariable_TimestampsBlank proves every timestamp shape the founder can

// hit is recognised as a variable (so tokenize replaces it with <*>), while a

// near-miss set of ordinary tokens is left exactly as it was (no over-blanking).

// founderLine is the exact production line the founder hit. Only the timestamp

// (date + clock) varies from copy to copy; everything else is identical.

func founderLine(date, clock string) string {
	return "[ " + date + " " + clock + " ] [ ERROR ] [ account-service , requestID = , traceID = <*> , spanID = <*> ] [ ERROR ] [ <*> ] <*> - Client side exception. [ code = ACCOUNT_NOT_FOUND , message = Not found account ]"
}

// TestMiner_TimestampsCollapseToOneTemplate feeds 50 copies of the founder's

// line that differ ONLY in the timestamp and asserts they collapse into a

// SINGLE drain template — the fix for the 2000+-pattern explosion. Before the

// timestamp masking each distinct date/time routed to its own drain-tree branch

// (the timestamp tokens were literal keys), minting one pattern per line.

func TestMiner_TimestampsCollapseToOneTemplate(t *testing.T) {
	m := NewMiner(0.4, 4, 100)

	firstID := ""
	for i := 0; i < 50; i++ {
		// Vary both the date and every clock field, including the colon-millis.
		date := "2026-07-" + pad2(1+i%28)
		clock := pad2(i%24) + ":" + pad2(i%60) + ":" + pad2((i*7)%60) + ":" + strconv.Itoa(100+i)
		id, tmpl, _ := m.Cluster(founderLine(date, clock))
		if id == "" {
			t.Fatalf("line %d produced no cluster", i)
		}
		if firstID == "" {
			firstID = id
			// The mined template must carry a wildcard where the timestamp was.
			if !strings.Contains(tmpl, "<*>") {
				t.Fatalf("template has no wildcard: %q", tmpl)
			}
		} else if id != firstID {
			t.Fatalf("line %d minted a new pattern %q (want the shared %q) — timestamps not masked", i, id, firstID)
		}
	}

	if n := len(m.Snapshot()); n != 1 {
		t.Fatalf("founder line collapsed to %d templates, want exactly 1", n)
	}
}

func pad2(n int) string {
	s := strconv.Itoa(n)
	if len(s) == 1 {
		return "0" + s
	}
	return s
}

func TestMiner_RemoveThenRelearnGivesTheSameID(t *testing.T) {
	m := NewMiner(0.4, 4, 100)
	line := "payment gateway timeout after 30s for order 81723"
	id, _, isNew := m.Cluster(line)
	if !isNew {
		t.Fatal("the first line did not create a template")
	}
	other, _, _ := m.Cluster("cache warmup finished in 12ms")
	if !m.Remove(id) {
		t.Fatalf("Remove(%q) = false for a learned template", id)
	}
	if m.Remove(id) {
		t.Fatal("a second Remove of the same ID reported it known")
	}
	for _, cluster := range m.Snapshot() {
		if cluster.ID == id {
			t.Fatal("the removed template is still in the snapshot")
		}
	}
	again, _, isNew := m.Cluster(line)
	if !isNew || again != id {
		t.Fatalf("re-learned ID = %q (new=%v), want %q as a new template", again, isNew, id)
	}
	if kept, _, isNew := m.Cluster("cache warmup finished in 40ms"); isNew || kept != other {
		t.Fatalf("removing one template disturbed another: %q new=%v, want %q", kept, isNew, other)
	}
	if m.Remove("p-000000000000") {
		t.Fatal("Remove of an unknown ID reported it known")
	}
}

// A template whose tokens no longer lead to the leaf it was filed under is

// still taken out of the tree, through the walk.

// filedIDs lists every template in the tree, with the leaf path it sits in.

// A full leaf evicts an older template, never the one being created, and the

// evicted one leaves both the tree and the cluster set; a restored miner has

// the same tree and set.

// generatedMinerLines builds count log lines from a few shapes whose literal

// words vary, so templates merge, compete within one leaf and gain wildcards.

func generatedMinerLines(seed uint64, count int) []string {
	words := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel"}
	state := seed
	next := func(n int) int {
		state = state*6364136223846793005 + 1442695040888963407
		return int((state >> 33) % uint64(n))
	}
	shapes := []func() string{
		func() string {
			return "user login failed for account " + words[next(len(words))] + " reason " + words[next(3)]
		},
		func() string {
			return "GET /api/v1/items status " + strconv.Itoa(200+next(4)*100) + " took " + strconv.Itoa(next(900)) + " ms"
		},
		func() string {
			return "worker pool scaling from " + strconv.Itoa(next(9)) + " to " + strconv.Itoa(next(9)) + " replicas " + words[next(len(words))]
		},
		func() string {
			return "job " + words[next(4)] + " " + words[next(len(words))] + " finished " + words[next(2)] + " " + words[next(len(words))]
		},
		func() string {
			return "job " + words[next(4)] + " " + words[next(len(words))] + " started " + words[next(len(words))] + " " + words[next(2)]
		},
	}
	// A long shape whose fixed leading words are under the similarity
	// threshold keeps several templates in one leaf, where a line can be
	// equally close to two of them.
	shapes = append(shapes, func() string {
		parts := []string{"audit", "event", "recorded", "for"}
		for range 9 {
			parts = append(parts, words[next(3)])
		}
		return strings.Join(parts, " ")
	})
	lines := make([]string, count)
	for index := range lines {
		lines[index] = shapes[next(len(shapes))]()
	}
	return lines
}

func TestMiner_SnapshotRestoreGivesTheSameIDs(t *testing.T) {
	original := NewMiner(0.4, 4, 100)
	for _, line := range generatedMinerLines(1, 1000) {
		original.Cluster(line)
	}
	restored := NewMiner(0.4, 4, 100)
	for _, cluster := range original.Snapshot() {
		restored.AddCluster(cluster.ID, strings.Join(cluster.Tokens, " "), cluster.Size)
	}
	for index, line := range generatedMinerLines(2, 1000) {
		want, wantTemplate, wantNew := original.Cluster(line)
		got, gotTemplate, gotNew := restored.Cluster(line)
		if got != want || gotTemplate != wantTemplate || gotNew != wantNew {
			t.Fatalf("line %d %q: restored miner gave %q %q new=%v, original %q %q new=%v", index, line, got, gotTemplate, gotNew, want, wantTemplate, wantNew)
		}
	}
}

// A line equally close to two templates of one leaf goes to the same one in a

// restored miner as in the original, whatever order the snapshot lists them.

func TestMiner_TieGoesToTheSameTemplateAfterRestore(t *testing.T) {
	for attempt := range 20 {
		original := NewMiner(0.4, 4, 100)
		first, _, _ := original.Cluster("audit a b c xa xb xc xd xe xf xg")
		second, _, isNew := original.Cluster("audit a b c ya yb yc yd ye yf yg")
		if !isNew || first == second {
			t.Fatal("the fixture needs two templates in one leaf")
		}
		restored := NewMiner(0.4, 4, 100)
		for _, cluster := range original.Snapshot() {
			restored.AddCluster(cluster.ID, strings.Join(cluster.Tokens, " "), cluster.Size)
		}
		line := "audit a b c xa xb yc yd za zb zc"
		want, _, _ := original.Cluster(line)
		if got, _, _ := restored.Cluster(line); got != want {
			t.Fatalf("attempt %d: the tie went to %q after restore, %q before", attempt, got, want)
		}
	}
}
