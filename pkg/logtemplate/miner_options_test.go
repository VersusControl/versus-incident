package logtemplate

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type evictionLog struct {
	ids, templates []string
	seqs           []uint64
}

func (log *evictionLog) record(eviction Eviction) {
	log.ids = append(log.ids, eviction.ID)
	log.templates = append(log.templates, eviction.Template)
	log.seqs = append(log.seqs, eviction.Seq)
}

// A miner past its global cap evicts the template matched least recently,
// reports every eviction with its ID and template, and never holds more
// templates than the cap.
func TestMinerGlobalCapEvictsTheLeastRecentlyMatched(t *testing.T) {
	var evicted evictionLog
	m := New(Options{MaxClusters: 3, OnEvict: evicted.record})
	ids := map[string]string{}
	for _, line := range []string{"alpha starts now", "bravo stops later today", "charlie waits", "alpha starts now"} {
		id, template, _ := m.Cluster(line)
		ids[template] = id
	}
	if len(evicted.ids) != 0 || m.Len() != 3 {
		t.Fatalf("under the cap: evicted %v, held %d", evicted.ids, m.Len())
	}
	// bravo is now the least recently matched; alpha matched last.
	newID, _, isNew := m.Cluster("delta is a brand new shape here")
	if !isNew {
		t.Fatal("the fourth shape matched an existing template")
	}
	if want := ids["bravo stops later today"]; !slices.Equal(evicted.ids, []string{want}) || evicted.templates[0] != "bravo stops later today" {
		t.Fatalf("evicted %v %q, want bravo %s", evicted.ids, evicted.templates, want)
	}
	if m.Len() != 3 || !slices.Contains(clusterIDs(m), newID) {
		t.Fatalf("held %v; the new template must stay and the count stay at the cap", clusterIDs(m))
	}
	for range 50 {
		m.Cluster("echo " + strings.Repeat("x ", 1+len(evicted.ids)%7))
	}
	if m.Len() > 3 {
		t.Fatalf("held %d templates over a cap of 3", m.Len())
	}
}

// Restored templates count as never matched; among them the smaller Size and
// then the lower ID go first, whatever order they were restored in.
func TestMinerGlobalCapOrderIsTheSameAfterAnyRestoreOrder(t *testing.T) {
	restore := [][3]string{{"p-cccccccccccc", "one two three", "5"}, {"p-aaaaaaaaaaaa", "four five", "5"}, {"p-bbbbbbbbbbbb", "six", "2"}}
	var first []string
	for attempt := range 6 {
		var evicted evictionLog
		m := New(Options{MaxClusters: 3, OnEvict: evicted.record})
		order := slices.Clone(restore)
		order[0], order[attempt%3] = order[attempt%3], order[0]
		for _, entry := range order {
			size, _ := strconv.Atoi(entry[2])
			m.AddCluster(entry[0], entry[1], size)
		}
		m.Cluster("seven eight nine ten")
		m.Cluster("eleven twelve thirteen fourteen fifteen")
		if attempt == 0 {
			first = evicted.ids
			if !slices.Equal(first, []string{"p-bbbbbbbbbbbb", "p-aaaaaaaaaaaa"}) {
				t.Fatalf("evicted %v, want the smaller Size then the lower ID", first)
			}
		} else if !slices.Equal(evicted.ids, first) {
			t.Fatalf("restore order %v evicted %v, first order %v", order, evicted.ids, first)
		}
	}
}

// A restore past the cap evicts too, and the callback fires for it.
func TestMinerRestorePastTheCapEvicts(t *testing.T) {
	var evicted evictionLog
	m := New(Options{MaxClusters: 2, OnEvict: evicted.record})
	m.AddCluster("p-000000000001", "a b", 9)
	m.AddCluster("p-000000000002", "c d e", 1)
	m.AddCluster("p-000000000003", "f", 4)
	if m.Len() != 2 || !slices.Equal(evicted.ids, []string{"p-000000000002"}) {
		t.Fatalf("held %v, evicted %v", clusterIDs(m), evicted.ids)
	}
	// Restoring an ID already held replaces it and evicts nothing.
	m.AddCluster("p-000000000003", "f", 5)
	if m.Len() != 2 || len(evicted.ids) != 1 {
		t.Fatalf("re-restore evicted %v", evicted.ids)
	}
}

// The existing per-leaf eviction reports through the same callback, with no
// global cap set.
func TestMinerLeafEvictionCallsTheCallback(t *testing.T) {
	var evicted evictionLog
	m := New(Options{MaxLeafClusters: 2, OnEvict: evicted.record})
	var ids []string
	for _, word := range []string{"xa", "ya", "za"} {
		id, _, _ := m.Cluster("audit a b c " + strings.TrimSpace(strings.Repeat(word+" ", 7)))
		ids = append(ids, id)
	}
	want := min(ids[0], ids[1])
	if !slices.Equal(evicted.ids, []string{want}) || !strings.HasPrefix(evicted.templates[0], "audit a b c ") {
		t.Fatalf("evicted %v %q, want %s", evicted.ids, evicted.templates, want)
	}
	if m.Len() != 2 {
		t.Fatalf("held %d", m.Len())
	}
}

// The callback runs after the miner's lock is released, so it may call the
// miner; a lock held during the callback would hang here.
func TestMinerEvictionCallbackMayCallTheMiner(t *testing.T) {
	var m *Miner
	seen := 0
	m = New(Options{MaxClusters: 1, OnEvict: func(Eviction) { seen += m.Len() }})
	m.Cluster("first shape")
	m.Cluster("second shape here")
	if seen != 1 {
		t.Fatalf("callback saw %d templates", seen)
	}
}

// Evictions are numbered in the order they happen, and a report can be
// checked against the miner: an evicted ID is no longer held until a line
// mints it again.
func TestMinerEvictionsAreNumberedAndCanBeRechecked(t *testing.T) {
	var m *Miner
	var evicted evictionLog
	held := map[string]bool{}
	m = New(Options{MaxClusters: 1, OnEvict: func(eviction Eviction) {
		evicted.record(eviction)
		held[eviction.ID] = m.Has(eviction.ID)
	}})
	first, _, _ := m.Cluster("first shape")
	second, _, _ := m.Cluster("second shape here")
	again, _, isNew := m.Cluster("first shape")
	if !isNew || again != first {
		t.Fatalf("the evicted line came back as %s new=%v, want %s new", again, isNew, first)
	}
	if !slices.Equal(evicted.ids, []string{first, second}) || !slices.Equal(evicted.seqs, []uint64{1, 2}) {
		t.Fatalf("evicted %v numbered %v", evicted.ids, evicted.seqs)
	}
	if held[first] || held[second] {
		t.Fatalf("an evicted ID was still held when reported: %v", held)
	}
	if !m.Has(first) || m.Has(second) {
		t.Fatal("Has does not follow the miner's templates")
	}
}

// fillOverflowedNode builds a miner whose one node has sent a key to its
// wildcard child, then evicts the templates under the node's other
// children, so pruning frees room in it. It returns the miner and the ID of
// the template the wildcard child holds.
func fillOverflowedNode(t *testing.T) (*Miner, string) {
	t.Helper()
	m := New(Options{MaxClusters: 4, MaxNodeChildren: 2, Depth: 1})
	m.Cluster("alpha conn open")
	m.Cluster("beta conn open")
	gamma, _, isNew := m.Cluster("gamma conn open")
	if !isNew {
		t.Fatal("the third key matched an existing template")
	}
	if id, template, _ := m.Cluster("gamma conn shut"); id != gamma || template != "gamma conn <*>" {
		t.Fatalf("the fixture's wildcard template is %s %q", id, template)
	}
	// Two templates elsewhere push alpha and beta, matched least recently,
	// out; their branches are pruned and the node holds only its wildcard
	// child.
	m.Cluster("delta")
	m.Cluster("epsilon zeta")
	m.Cluster("omega")
	if m.Has(gamma) == false || m.Len() != 4 {
		t.Fatalf("held %v", clusterIDs(m))
	}
	root := m.tree[3]
	if root == nil || len(root.children) != 1 || root.children["<*>"] == nil {
		t.Fatalf("the fixture did not free room in the node: %v", root)
	}
	return m, gamma
}

// A key the full node once sent to its wildcard child keeps going there
// after pruning frees room, so it still reaches its template.
func TestMinerPruningKeepsRoutingToTheWildcardTemplate(t *testing.T) {
	m, gamma := fillOverflowedNode(t)
	id, template, isNew := m.Cluster("gamma conn closed")
	if isNew || id != gamma || template != "gamma conn <*>" {
		t.Fatalf("a known shape was minted again: %s %q new=%v, want %s", id, template, isNew, gamma)
	}
}

// An identical line keeps its ID and adds to the template's size after
// pruning frees room in the node it was routed through.
func TestMinerPruningKeepsAnIdenticalLinesID(t *testing.T) {
	m, gamma := fillOverflowedNode(t)
	size := func() int {
		for _, cluster := range m.Snapshot() {
			if cluster.ID == gamma {
				return cluster.Size
			}
		}
		return 0
	}
	before := size()
	id, _, isNew := m.Cluster("gamma conn open")
	if isNew || id != gamma || size() != before+1 {
		t.Fatalf("the same line gave %s new=%v size %d, want %s size %d", id, isNew, size(), gamma, before+1)
	}
}

// A miner restored from a snapshot has no record of which nodes once sent
// keys to their wildcard child, and still sends a known line to the
// wildcard template it matches instead of minting it again.
func TestMinerRestoredMinerKeepsTheWildcardTemplate(t *testing.T) {
	options := Options{MaxClusters: 3, MaxNodeChildren: 2, Depth: 1}
	m := New(options)
	m.Cluster("alpha conn reset")
	m.Cluster("beta conn reset")
	gamma, _, _ := m.Cluster("gamma conn reset")
	if id, template, isNew := m.Cluster("delta conn reset"); isNew || id != gamma || template != "<*> conn reset" {
		t.Fatalf("the fixture's wildcard template is %s %q new=%v", id, template, isNew)
	}
	// Two templates elsewhere evict alpha and beta.
	m.Cluster("solo")
	m.Cluster("pair of")
	if !m.Has(gamma) || m.Len() != 3 {
		t.Fatalf("held %v", clusterIDs(m))
	}
	live, _, liveNew := m.Cluster("epsilon conn reset")
	if liveNew || live != gamma {
		t.Fatalf("live miner minted %s new=%v, want %s", live, liveNew, gamma)
	}
	restored := New(options)
	for _, cluster := range m.Snapshot() {
		restored.AddCluster(cluster.ID, strings.Join(cluster.Tokens, " "), cluster.Size)
	}
	id, template, isNew := restored.Cluster("zeta conn reset")
	if isNew || id != gamma || template != "<*> conn reset" {
		t.Fatalf("restored miner gave %s %q new=%v, want %s", id, template, isNew, gamma)
	}
	if restored.Len() != 3 {
		t.Fatalf("restored miner holds %v", clusterIDs(restored))
	}
}

// Under a cap the tree stays bounded: no node holds more than the node bound
// plus the wildcard child, and branches whose templates were evicted are
// removed.
func TestMinerCapBoundsTheTree(t *testing.T) {
	m := New(Options{MaxClusters: 20, MaxNodeChildren: 5})
	for index := range 2000 {
		// Leading words never repeat, so each line asks for a new branch.
		word := "w" + strings.Repeat("q", index%13) + string(rune('a'+index%26)) + string(rune('a'+index/26%26)) + string(rune('a'+index/676%26))
		m.Cluster(word + " " + word + "x " + word + "y tail")
	}
	if m.Len() > 20 {
		t.Fatalf("held %d templates", m.Len())
	}
	nodes, widest, leaves := 0, 0, 0
	var walk func(n *node)
	walk = func(n *node) {
		nodes++
		widest = max(widest, len(n.children))
		if len(n.clusters) > 0 {
			leaves++
		}
		if n.empty() {
			t.Fatal("an empty branch was left in the tree")
		}
		for _, child := range n.children {
			walk(child)
		}
	}
	for _, root := range m.tree {
		walk(root)
	}
	if widest > 6 {
		t.Fatalf("a node holds %d children, bound 5 plus the wildcard", widest)
	}
	if limit := 20 * (4 + 1); nodes > limit {
		t.Fatalf("tree holds %d nodes for 20 templates", nodes)
	}
	if leaves == 0 {
		t.Fatal("no template is filed")
	}
	// Every held template is filed exactly once.
	if filed := filedIDs(m); len(filed) != m.Len() {
		t.Fatalf("filed %d, held %d", len(filed), m.Len())
	}
}

// Without the opt-in a token with a digit outside the alphanumeric ID shape
// (a percentage, a ratio, a quoted ID) stays a literal, so each value mints its
// own template; with it, every token with a digit is a variable and those
// lines share one template.
func TestMinerDigitsAreVariablesOnlyWhenAskedFor(t *testing.T) {
	lines := []string{"disk 91% used replicas 3/3 id 'a1'", "disk 97% used replicas 1/3 id 'b7'", "disk 9% used replicas 2/3 id 'c2'"}
	plain := New(Options{})
	digits := New(Options{DigitsAreVariables: true})
	var plainTemplates []string
	var digitIDs []string
	for _, line := range lines {
		_, template, _ := plain.Cluster(line)
		plainTemplates = append(plainTemplates, template)
		id, template, _ := digits.Cluster(line)
		digitIDs = append(digitIDs, id)
		if template != "disk <*> used replicas <*> id <*>" {
			t.Fatalf("with digits as variables %q mined %q", line, template)
		}
	}
	if plainTemplates[0] != lines[0] {
		t.Fatalf("by default %q mined %q; a token with a digit became a variable", lines[0], plainTemplates[0])
	}
	if digitIDs[0] != digitIDs[1] || digitIDs[1] != digitIDs[2] || digits.Len() != 1 {
		t.Fatalf("with digits as variables: ids %v, held %d", digitIDs, digits.Len())
	}
	if got := Tokenize("load 91% ok"); got[1] != "91%" {
		t.Fatalf("the default tokenizer gave %v", got)
	}
}

// The package imports nothing from this module, so any learner can use it
// without pulling the agent in.
func TestMinerPackageIsALeaf(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		source, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), file, source, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, spec := range parsed.Imports {
			if path := strings.Trim(spec.Path.Value, `"`); strings.Contains(path, ".") {
				t.Errorf("%s imports %s; the miner uses the standard library only", file, path)
			}
		}
		checked++
	}
	if checked == 0 {
		t.Fatal("no source file was checked")
	}
}
