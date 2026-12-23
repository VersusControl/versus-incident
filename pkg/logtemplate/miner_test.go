package logtemplate

import (
	"encoding/hex"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// newDefaultMiner builds a miner the way the main agent does.
func newDefaultMiner(similarity float64, depth, leafClusters int) *Miner {
	return New(Options{SimilarityThreshold: similarity, Depth: depth, MaxLeafClusters: leafClusters})
}

func TestNewPatternID_SHA256(t *testing.T) {
	tokens := []string{"hello", "world"}
	const want = "p-b94d27b9934d"

	got := newPatternID(tokens)
	if got != want {
		t.Fatalf("newPatternID() = %q, want %q", got, want)
	}
	if len(got) != 14 {
		t.Fatalf("len(newPatternID()) = %d, want 14", len(got))
	}
	hexPart := got[2:]
	if _, err := hex.DecodeString(hexPart); err != nil {
		t.Fatalf("newPatternID() hex suffix is invalid: %v", err)
	}
	if hexPart != strings.ToLower(hexPart) {
		t.Fatalf("newPatternID() suffix = %q, want lowercase hex", hexPart)
	}
	if again := newPatternID(tokens); again != got {
		t.Fatalf("newPatternID() is unstable: first %q, second %q", got, again)
	}
	if distinct := newPatternID([]string{"hello", "versus"}); distinct == got {
		t.Fatalf("distinct token lists produced the same ID %q", got)
	}
}

func TestIsVariable_TimestampsBlank(t *testing.T) {
	blank := []struct{ name, tok string }{
		{"iso date", "2026-07-01"},
		{"clock hh:mm:ss", "11:21:55"},
		{"clock colon millis (founder)", "11:21:55:471"},
		{"clock dot millis", "11:21:55.471"},
		{"clock comma millis", "11:21:55,471"},
		{"iso8601 combined", "2026-07-01T11:21:55"},
		{"iso8601 frac + Z", "2026-07-01T11:21:55.471Z"},
		{"iso8601 frac + offset", "2026-07-01T11:21:55.471+07:00"},
	}
	for _, tc := range blank {
		if !isVariable(tc.tok, false) {
			t.Errorf("%s: isVariable(%q) = false, want true (timestamp must blank)", tc.name, tc.tok)
		}
	}

	// Near-miss: ordinary tokens keep whatever classification they had before —
	// the timestamp rules must not newly change any of them. A plain hyphenated
	// word / SCREAMING_CASE constant stays a literal; a bare number, a UUID and
	// a version-ish alnum keep their existing (pre-change) variable treatment.
	notTimestamp := []struct {
		name string
		tok  string
		want bool
	}{
		{"service name", "account-service", false},
		{"screaming constant", "ACCOUNT_NOT_FOUND", false},
		{"dotted version", "v1.2.3", true}, // alnum-with-letter, unchanged
		{"bare year", "2026", true},        // pure number, unchanged
		{"plain word", "exception", false}, // no digits
		{"bad date (2 digit year)", "26-7-1", false},
		{"bad clock (single field)", "11:21", false},
	}
	for _, tc := range notTimestamp {
		if got := isVariable(tc.tok, false); got != tc.want {
			t.Errorf("%s: isVariable(%q) = %v, want %v (timestamp rules over-/under-reached)", tc.name, tc.tok, got, tc.want)
		}
	}
}

func TestMiner_RemoveRestoredTemplate(t *testing.T) {
	m := newDefaultMiner(0.4, 4, 100)
	m.AddCluster("p-aaaaaaaaaaaa", "disk usage high on node <*>", 3)
	filed := m.descend(Tokenize("disk usage high on node worker"), false)
	// The leading tokens now point to another branch, so only the walk can
	// find the template.
	m.clusters["p-aaaaaaaaaaaa"].Tokens[1] = "space"
	if m.descend(m.clusters["p-aaaaaaaaaaaa"].Tokens, false) == filed {
		t.Fatal("the fixture did not move the template's path")
	}
	if !m.Remove("p-aaaaaaaaaaaa") {
		t.Fatal("the restored template was not known")
	}
	if len(filed.clusters) != 0 {
		t.Fatalf("the removed template is still filed: %+v", filed.clusters)
	}
	if _, _, isNew := m.Cluster("disk usage high on node worker"); !isNew {
		t.Fatal("a line matched a removed template")
	}
}

func filedIDs(m *Miner) []string {
	var out []string
	var walk func(path string, node *node)
	walk = func(path string, node *node) {
		for _, cluster := range node.clusters {
			out = append(out, path+" "+cluster.ID)
		}
		for key, child := range node.children {
			walk(path+"/"+key, child)
		}
	}
	for length, root := range m.tree {
		walk(strconv.Itoa(length), root)
	}
	sort.Strings(out)
	return out
}

func clusterIDs(m *Miner) []string {
	out := []string{}
	for _, cluster := range m.Snapshot() {
		out = append(out, cluster.ID)
	}
	sort.Strings(out)
	return out
}

func TestMiner_EvictionKeepsTheNewTemplateAndRestoresIdentically(t *testing.T) {
	m := newDefaultMiner(0.4, 4, 2)
	ids := []string{}
	for _, word := range []string{"xa", "ya", "za"} {
		line := "audit a b c " + strings.TrimSpace(strings.Repeat(word+" ", 7))
		id, _, isNew := m.Cluster(line)
		if !isNew {
			t.Fatalf("%q matched an existing template", line)
		}
		ids = append(ids, id)
	}
	filed := filedIDs(m)
	set := clusterIDs(m)
	if len(filed) != 2 || len(set) != 2 {
		t.Fatalf("filed = %v, set = %v; want two templates", filed, set)
	}
	if !slices.Contains(set, ids[2]) {
		t.Fatalf("the template just created was evicted: set %v, new %s", set, ids[2])
	}
	evicted := min(ids[0], ids[1])
	if slices.Contains(set, evicted) {
		t.Fatalf("the lower-ID tie %s was kept: %v", evicted, set)
	}
	for _, entry := range filed {
		if strings.HasSuffix(entry, evicted) {
			t.Fatalf("the evicted template is still filed: %v", filed)
		}
	}
	restored := newDefaultMiner(0.4, 4, 2)
	for _, cluster := range m.Snapshot() {
		restored.AddCluster(cluster.ID, strings.Join(cluster.Tokens, " "), cluster.Size)
	}
	if fmt.Sprint(filedIDs(restored)) != fmt.Sprint(filed) || fmt.Sprint(clusterIDs(restored)) != fmt.Sprint(set) {
		t.Fatalf("restored tree %v set %v, original tree %v set %v", filedIDs(restored), clusterIDs(restored), filed, set)
	}
	// Restoring the same ID twice files it once.
	restored.AddCluster(ids[2], "audit a b c za za za za za za za", 1)
	if fmt.Sprint(filedIDs(restored)) != fmt.Sprint(filed) {
		t.Fatalf("a second restore of one ID filed it twice: %v", filedIDs(restored))
	}
	// Learning goes on the same way in both.
	for _, word := range []string{"qa", "xa", "ra", "ya"} {
		line := "audit a b c " + strings.TrimSpace(strings.Repeat(word+" ", 7))
		want, _, _ := m.Cluster(line)
		if got, _, _ := restored.Cluster(line); got != want {
			t.Fatalf("%q: restored %s, original %s", line, got, want)
		}
	}
	if fmt.Sprint(filedIDs(restored)) != fmt.Sprint(filedIDs(m)) || fmt.Sprint(clusterIDs(restored)) != fmt.Sprint(clusterIDs(m)) {
		t.Fatalf("trees diverged after more learning: %v vs %v", filedIDs(restored), filedIDs(m))
	}
}
