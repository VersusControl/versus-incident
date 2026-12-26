package logtemplate

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// minerState is every template with its size, and the filed tree, so a
// test can tell whether anything changed.
func minerState(m *Miner) string {
	templates := []string{}
	for _, cluster := range m.Snapshot() {
		templates = append(templates, fmt.Sprintf("%s %q %d", cluster.ID, strings.Join(cluster.Tokens, " "), cluster.Size))
	}
	slices.Sort(templates)
	nodes := 0
	var walk func(n *node)
	walk = func(n *node) {
		nodes++
		for _, child := range n.children {
			walk(child)
		}
	}
	for _, root := range m.tree {
		walk(root)
	}
	return fmt.Sprintf("%v filed=%v nodes=%d", templates, filedIDs(m), nodes)
}

// A refused eviction leaves the templates and the tree as they were, mints
// nothing, reports no eviction and returns no ID.
func TestMinerRefusedEvictionChangesNothing(t *testing.T) {
	var asked []Eviction
	var evicted evictionLog
	m := New(Options{MaxClusters: 2, OnEvict: evicted.record, MayEvict: func(candidate Eviction) bool {
		asked = append(asked, candidate)
		return false
	}})
	first, _, _ := m.Cluster("alpha starts now")
	m.Cluster("bravo stops later today")
	before := minerState(m)
	id, template, isNew := m.Cluster("charlie is a new shape here")
	if id != "" || template != "" || isNew {
		t.Fatalf("a refused line returned %q %q new=%v", id, template, isNew)
	}
	if after := minerState(m); after != before {
		t.Fatalf("a refused line changed the miner:\n before %s\n after  %s", before, after)
	}
	if len(evicted.ids) != 0 || m.Len() != 2 {
		t.Fatalf("evicted %v, held %d", evicted.ids, m.Len())
	}
	if len(asked) != 1 || asked[0].ID != first || asked[0].Template != "alpha starts now" || asked[0].Seq != 1 {
		t.Fatalf("asked %+v, want the least recently matched template", asked)
	}
	// A restore past the cap is refused the same way.
	m.AddCluster("p-000000000009", "delta restored line", 1)
	if after := minerState(m); after != before || m.Refused() != 2 {
		t.Fatalf("a refused restore changed the miner or was not counted: refused %d\n %s", m.Refused(), after)
	}
}

// An allowed eviction does what a miner without MayEvict does, and the
// candidate asked about is the template then evicted.
func TestMinerAllowedEvictionWorksAsWithoutTheHook(t *testing.T) {
	var asked []Eviction
	var withHook, without evictionLog
	hooked := New(Options{MaxClusters: 3, OnEvict: withHook.record, MayEvict: func(candidate Eviction) bool {
		asked = append(asked, candidate)
		return true
	}})
	plain := New(Options{MaxClusters: 3, OnEvict: without.record})
	for index := range 200 {
		line := fmt.Sprintf("shape%c %s tail", 'a'+index%7, strings.Repeat("w ", index%5))
		id, template, isNew := hooked.Cluster(line)
		wantID, wantTemplate, wantNew := plain.Cluster(line)
		if id != wantID || template != wantTemplate || isNew != wantNew {
			t.Fatalf("line %d: %s %q %v, without the hook %s %q %v", index, id, template, isNew, wantID, wantTemplate, wantNew)
		}
	}
	if minerState(hooked) != minerState(plain) || hooked.Refused() != 0 {
		t.Fatalf("an allowing hook changed the miner: refused %d", hooked.Refused())
	}
	if len(withHook.ids) == 0 || !slices.Equal(withHook.ids, without.ids) {
		t.Fatalf("evictions %v, without the hook %v", withHook.ids, without.ids)
	}
	if len(asked) != len(withHook.ids) {
		t.Fatalf("asked %d times for %d evictions", len(asked), len(withHook.ids))
	}
	for index, candidate := range asked {
		if candidate.ID != withHook.ids[index] || candidate.Seq != withHook.seqs[index] || candidate.Template != withHook.templates[index] {
			t.Fatalf("asked about %+v, evicted %s seq %d", candidate, withHook.ids[index], withHook.seqs[index])
		}
	}
}

// A line that matches a template the miner holds is never refused, and the
// hook is not asked about it; nor about a new line whose leaf makes room.
func TestMinerMatchingLineIsNeverRefused(t *testing.T) {
	asked := 0
	m := New(Options{MaxClusters: 2, MayEvict: func(Eviction) bool { asked++; return false }})
	known, _, _ := m.Cluster("payment gateway failed again for order")
	m.Cluster("cache layer state is a b c d e f g h")
	id, template, isNew := m.Cluster("payment gateway failed again for invoice")
	if id != known || isNew || template != "payment gateway failed again for <*>" || asked != 0 {
		t.Fatalf("a matching line gave %s %q new=%v after %d asks, want %s", id, template, isNew, asked, known)
	}
	// One template per leaf: a new shape in a full leaf evicts that leaf's
	// template, which the cap does not ask about.
	m = New(Options{MaxClusters: 2, MaxLeafClusters: 1, MayEvict: func(Eviction) bool { asked++; return false }})
	m.Cluster("payment gateway failed again for order")
	m.Cluster("cache layer state is a b c d e f g h")
	replaced, _, isNew := m.Cluster("cache layer state is i j k l m n o p")
	if replaced == "" || !isNew || asked != 0 || m.Refused() != 0 {
		t.Fatalf("a full leaf's own eviction was asked or refused: %q new=%v asked=%d", replaced, isNew, asked)
	}
}

// Refused counts every line and restore the hook turned away.
func TestMinerRefusedCountsEachRefusal(t *testing.T) {
	m := New(Options{MaxClusters: 1, MayEvict: func(Eviction) bool { return false }})
	m.Cluster("only shape here")
	for index := range 3 {
		if id, _, _ := m.Cluster(fmt.Sprintf("other%c shape", 'a'+index)); id != "" {
			t.Fatalf("refusal %d minted %s", index, id)
		}
	}
	m.Cluster("only shape here")
	if m.Refused() != 3 || m.Len() != 1 {
		t.Fatalf("refused %d, held %d", m.Refused(), m.Len())
	}
}

// A hook that panics fails the line it was asked for, and the miner still
// takes the next one.
func TestMinerWorksAfterAHookPanics(t *testing.T) {
	broken := true
	m := New(Options{MaxClusters: 1, MayEvict: func(Eviction) bool {
		if broken {
			panic("broken hook")
		}
		return true
	}})
	m.Cluster("first line")
	for name, call := range map[string]func(){
		"a new line":          func() { m.Cluster("another longer line") },
		"a restored template": func() { m.AddCluster("restored", "a restored template here", 1) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s did not reach the hook", name)
				}
			}()
			call()
		}()
		if !m.mu.TryLock() {
			t.Fatalf("the miner stays locked after %s panicked", name)
		}
		m.mu.Unlock()
	}
	broken = false
	if id, _, isNew := m.Cluster("another longer line"); id == "" || !isNew {
		t.Fatalf("the next line gave %q, new=%v, want a new template", id, isNew)
	}
}
