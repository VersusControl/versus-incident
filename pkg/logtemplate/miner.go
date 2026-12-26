// Package logtemplate learns log templates: it groups log lines of the same
// shape and names each group with a stable ID. It imports nothing from the
// agent, so any learner can mine lines without pulling the agent in.
package logtemplate

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"slices"
	"strings"
	"sync"
)

// Miner is a small, dependency-free, Drain-style log clusterer.
//
// The classic Drain algorithm uses a fixed-depth prefix tree where the first
// few tokens index into buckets, and each leaf holds a list of templates. To
// classify an incoming log line:
//
//  1. Tokenize the message and replace tokens that look like variables
//     (numbers, IPs, UUIDs, hex, IDs) with the wildcard `<*>` so that
//     "user_id=42" and "user_id=99" share a structural shape.
//  2. Walk the tree using `len(tokens)` as the first bucket key (so messages
//     of different lengths never collide), then the first N non-wildcard
//     tokens as inner bucket keys.
//  3. At the leaf, pick the existing template with the highest token-by-token
//     similarity. If similarity ≥ threshold, merge (replace differing tokens
//     with `<*>`) and return that template's ID. Otherwise, register a new
//     template.
//
// This implementation is intentionally simpler than full Drain3 (no
// parameter masking learning, no parser tree compaction) but covers the
// 95% case for production logs.
type Miner struct {
	mu                  sync.Mutex
	tree                map[int]*node // first key: token count
	depth               int           // tree depth (default 4)
	maxChildren         int
	similarityThreshold float64
	clusters            map[string]*Cluster // patternID → cluster

	maxClusters        int
	maxNodeChildren    int
	digitsAreVariables bool
	onEvict            func(Eviction)
	mayEvict           func(Eviction) bool
	// refused counts the new templates and restores MayEvict turned away.
	refused uint64
	// evictions counts the evictions so far; it numbers Eviction.Seq.
	evictions uint64
	// tick counts Cluster calls; a template's lastSeen is the tick it last
	// matched or was created at, and orders the global eviction.
	tick uint64
}

type node struct {
	children map[string]*node
	clusters []*Cluster
	// overflowed is set once the node, full, sent a new key to its
	// wildcard child. From then on every key without a child goes there,
	// even after pruning frees room, so a line keeps reaching the
	// template it reached before.
	overflowed bool
}

// Cluster is one learned log template plus its observation count.
type Cluster struct {
	ID     string   // "p-<12 lowercase hex>"
	Tokens []string // current template tokens (with `<*>` for variables)
	Size   int      // total observations matched into this cluster

	// lastSeen is the Cluster call that last matched or created the
	// template; zero for a template restored with AddCluster.
	lastSeen uint64
}

// Options configures a Miner. The zero value of every field keeps the
// default, and the defaults are the main agent's miner exactly.
type Options struct {
	// SimilarityThreshold is the share of equal tokens a line needs to join
	// a template (default 0.4).
	SimilarityThreshold float64
	// Depth is how many leading tokens route a line to its leaf (default 4).
	Depth int
	// MaxLeafClusters is the most templates one leaf holds (default 100). A
	// new template in a full leaf evicts the leaf's template with the
	// smallest Size, the lower ID on a tie.
	MaxLeafClusters int
	// MaxClusters, when above zero, is the most templates the miner holds.
	// A new template past it evicts the template matched least recently;
	// templates restored with AddCluster count as never matched, and among
	// equals the smaller Size, then the lower ID, goes first. The order
	// depends only on the lines seen and the templates restored, never on
	// map order or time. With a cap the tree is bounded too: a node holds at
	// most MaxNodeChildren children plus one wildcard child, and a branch
	// with no template left is removed.
	MaxClusters int
	// MaxNodeChildren is the most children a tree node holds under
	// MaxClusters before new keys route to the wildcard child (default 100
	// when MaxClusters is set; unused without it).
	MaxNodeChildren int
	// DigitsAreVariables treats every token that contains a digit as a
	// variable: request IDs, plain hex IDs, counters and versions all
	// become `<*>`. It is off by default because it changes templates and
	// their IDs.
	DigitsAreVariables bool
	// OnEvict, when set, is called once for every template the miner
	// evicts, by a full leaf or by MaxClusters. It runs on the goroutine
	// whose Cluster or AddCluster call evicted, after the miner's lock is
	// released and before that call returns, so it may call the miner.
	// Remove and Reset do not call it.
	//
	// For exact eviction bookkeeping, call Cluster and AddCluster on one
	// miner from one goroutine: every eviction is then reported before the
	// next call can mint the same ID again. With several goroutines a
	// report can arrive after another goroutine minted the ID again; the
	// callback can ask Has(ID) whether the ID is held again, and Seq puts
	// reports that arrive out of order back in order.
	OnEvict func(Eviction)
	// MayEvict, when set, is asked before MaxClusters evicts a template,
	// with the template it would evict. When it returns false nothing is
	// evicted and the new template is not made: Cluster returns an empty
	// ID, an empty template and isNew false, AddCluster restores nothing,
	// the templates and the tree stay as they were, and Refused counts it.
	// A line that matches a template it already holds is never refused,
	// because matching runs first. A full leaf's eviction is not asked.
	// It runs on the caller's goroutine with the miner's lock held, so it
	// must not call the miner. Nil evicts as without it.
	MayEvict func(Eviction) bool
}

// Eviction is one template the miner evicted.
type Eviction struct {
	ID       string
	Template string
	// Seq numbers the miner's evictions from one, in the order they
	// happened.
	Seq uint64
}

// New builds a Miner from options.
func New(options Options) *Miner {
	if options.SimilarityThreshold <= 0 {
		options.SimilarityThreshold = 0.4
	}
	if options.Depth <= 0 {
		options.Depth = 4
	}
	if options.MaxLeafClusters <= 0 {
		options.MaxLeafClusters = 100
	}
	if options.MaxClusters < 0 {
		options.MaxClusters = 0
	}
	if options.MaxClusters > 0 && options.MaxNodeChildren <= 0 {
		options.MaxNodeChildren = 100
	}
	if options.MaxClusters == 0 {
		options.MaxNodeChildren = 0
	}
	return &Miner{
		tree:                make(map[int]*node),
		depth:               options.Depth,
		maxChildren:         options.MaxLeafClusters,
		similarityThreshold: options.SimilarityThreshold,
		clusters:            make(map[string]*Cluster),
		maxClusters:         options.MaxClusters,
		maxNodeChildren:     options.MaxNodeChildren,
		digitsAreVariables:  options.DigitsAreVariables,
		onEvict:             options.OnEvict,
		mayEvict:            options.MayEvict,
	}
}

// report hands a call's evictions to OnEvict; the caller has released the
// lock.
func (m *Miner) report(evicted []Eviction) {
	if m.onEvict == nil {
		return
	}
	for _, e := range evicted {
		m.onEvict(e)
	}
}

// evicted records one eviction under the lock and numbers it.
func (m *Miner) evicted(victim *Cluster) Eviction {
	m.evictions++
	return Eviction{ID: victim.ID, Template: strings.Join(victim.Tokens, " "), Seq: m.evictions}
}

// Has reports whether the miner holds a template with this ID.
func (m *Miner) Has(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.clusters[id] != nil
}

// Len is how many templates the miner holds.
func (m *Miner) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.clusters)
}

// AddCluster pre-registers a known cluster (used when loading a catalog from
// disk so mining can resume against existing patterns). Under MaxClusters a
// restore past the cap evicts as a new template does.
func (m *Miner) AddCluster(id string, template string, size int) {
	m.report(m.addCluster(id, m.tokenize(template), size))
}

func (m *Miner) addCluster(id string, tokens []string, size int) []Eviction {
	m.mu.Lock()
	defer m.mu.Unlock()
	cl := &Cluster{ID: id, Tokens: tokens, Size: size}
	if m.maxClusters > 0 && m.clusters[id] == nil && len(m.clusters) >= m.maxClusters && !m.allowEviction() {
		return nil
	}
	if previous := m.clusters[id]; previous != nil {
		m.unfile(previous)
	}
	var evicted []Eviction
	if m.maxClusters > 0 && m.clusters[id] == nil && len(m.clusters) >= m.maxClusters {
		evicted = append(evicted, m.evictLeastRecent())
	}
	m.clusters[id] = cl
	m.indexCluster(cl)
	return evicted
}

// Cluster classifies a single message and returns the matched (or newly
// created) cluster ID, the (post-merge) template tokens joined by space,
// and a flag indicating whether this was the first time we saw the pattern.
// The ID is empty for an empty line, and for a line Options.MayEvict kept
// from being learned.
// Evictions it causes are reported to Options.OnEvict before it returns; see
// there for calling it from one goroutine when the reports must be exact.
func (m *Miner) Cluster(message string) (id string, template string, isNew bool) {
	tokens := m.tokenize(message)
	if len(tokens) == 0 {
		return "", "", false
	}
	id, template, isNew, evicted := m.cluster(tokens)
	m.report(evicted)
	return id, template, isNew
}

func (m *Miner) cluster(tokens []string) (string, string, bool, []Eviction) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tick++
	var leaf *node
	if m.maxNodeChildren > 0 {
		// Under a cap a line first looks for a template it matches, also
		// through wildcard children, before a new branch is made for it.
		// A restored miner has no record of which nodes once sent keys
		// to their wildcard child, so this search is what keeps a known
		// line on its template after a restore.
		if root := m.tree[len(tokens)]; root != nil {
			leaf = m.matchingLeaf(root, tokens, 0)
		}
	}
	if leaf == nil && m.mayEvict != nil && m.capEvictionAhead(tokens) && !m.allowEviction() {
		// No template matches, so the line would mint one, and minting
		// needs an eviction the caller turned away. Nothing is built.
		return "", "", false, nil
	}
	if leaf == nil {
		leaf = m.descend(tokens, true)
	}
	best := -1.0
	var match *Cluster
	for _, c := range leaf.clusters {
		sim := tokenSimilarity(c.Tokens, tokens)
		// Equal similarity goes to the lower ID, not the template filed
		// first, so a miner restored from a snapshot, whose order is not
		// kept, picks the same template.
		if sim > best || sim == best && c.ID < match.ID {
			best = sim
			match = c
		}
	}
	if match != nil && best >= m.similarityThreshold {
		// merge
		match.Tokens = mergeTemplates(match.Tokens, tokens)
		match.Size++
		match.lastSeen = m.tick
		return match.ID, strings.Join(match.Tokens, " "), false, nil
	}

	// new cluster
	cl := &Cluster{
		ID:       newPatternID(tokens),
		Tokens:   append([]string(nil), tokens...),
		Size:     1,
		lastSeen: m.tick,
	}
	var evicted []Eviction
	if len(leaf.clusters) >= m.maxChildren {
		// LRU-ish eviction: drop the smallest-Size cluster already filed,
		// never the one being created. Ties go to the lower ID, so a
		// restored miner evicts the same one. The evicted template leaves
		// both the leaf and the cluster set.
		minIdx := 0
		for i, c := range leaf.clusters {
			smallest := leaf.clusters[minIdx]
			if c.Size < smallest.Size || c.Size == smallest.Size && c.ID < smallest.ID {
				minIdx = i
			}
		}
		victim := leaf.clusters[minIdx]
		leaf.clusters = slices.Delete(leaf.clusters, minIdx, minIdx+1)
		delete(m.clusters, victim.ID)
		evicted = append(evicted, m.evicted(victim))
	}
	if previous := m.clusters[cl.ID]; previous != nil {
		// An ID already in the set, such as a restored template's, is
		// unfiled first, so no template stays filed outside the set.
		m.unfileKeeping(previous, leaf)
	} else if m.maxClusters > 0 && len(m.clusters) >= m.maxClusters {
		// The leaf is not filed yet with the new template, so the victim
		// is never the one being created; the leaf the walk reached stays
		// in the tree even if the victim emptied it, since it is filed
		// next.
		evicted = append(evicted, m.evictLeastRecent(leaf))
	}
	leaf.clusters = append(leaf.clusters, cl)
	m.clusters[cl.ID] = cl
	return cl.ID, strings.Join(cl.Tokens, " "), true, evicted
}

// evictLeastRecent removes the template matched least recently: the lowest
// lastSeen, then the smaller Size, then the lower ID. keep is a leaf the
// caller is about to file into, so it is not pruned.
func (m *Miner) evictLeastRecent(keep ...*node) Eviction {
	victim := m.leastRecent()
	delete(m.clusters, victim.ID)
	m.unfileKeeping(victim, keep...)
	return m.evicted(victim)
}

// leastRecent is the template MaxClusters evicts next.
func (m *Miner) leastRecent() *Cluster {
	var victim *Cluster
	for _, c := range m.clusters {
		if victim == nil || c.lastSeen < victim.lastSeen ||
			c.lastSeen == victim.lastSeen && (c.Size < victim.Size || c.Size == victim.Size && c.ID < victim.ID) {
			victim = c
		}
	}
	return victim
}

// allowEviction asks MayEvict about the template MaxClusters would evict
// next, and counts a refusal. Without MayEvict every eviction is allowed.
func (m *Miner) allowEviction() bool {
	if m.mayEvict == nil {
		return true
	}
	victim := m.leastRecent()
	if victim == nil || m.mayEvict(Eviction{ID: victim.ID, Template: strings.Join(victim.Tokens, " "), Seq: m.evictions + 1}) {
		return true
	}
	m.refused++
	return false
}

// capEvictionAhead reports whether minting a template from tokens, which
// match no template, would make MaxClusters evict one: the set is full, the
// ID is new, and the leaf the line goes to is not full, since a full leaf
// makes room itself.
func (m *Miner) capEvictionAhead(tokens []string) bool {
	if m.maxClusters == 0 || len(m.clusters) < m.maxClusters || m.clusters[newPatternID(tokens)] != nil {
		return false
	}
	leaf := m.existingLeaf(tokens)
	return leaf == nil || len(leaf.clusters) < m.maxChildren
}

// existingLeaf is the leaf descend would reach for tokens, or nil when the
// walk would have to build part of the path.
func (m *Miner) existingLeaf(tokens []string) *node {
	n := m.tree[len(tokens)]
	for i := 0; n != nil && i < m.depth && i < len(tokens); i++ {
		key := tokens[i]
		if isWildcard(key) || m.isVariable(key) {
			key = "<*>"
		}
		child := n.children[key]
		if child == nil && m.maxNodeChildren > 0 && key != "<*>" && (n.overflowed || len(n.children) >= m.maxNodeChildren) {
			child = n.children["<*>"]
		}
		n = child
	}
	return n
}

// Refused is how many new templates and restores MayEvict turned away.
func (m *Miner) Refused() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refused
}

// Snapshot returns a copy of every learned cluster — used for catalog
// persistence and admin endpoints.
func (m *Miner) Snapshot() []Cluster {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Cluster, 0, len(m.clusters))
	for _, c := range m.clusters {
		out = append(out, Cluster{
			ID:     c.ID,
			Tokens: append([]string(nil), c.Tokens...),
			Size:   c.Size,
		})
	}
	return out
}

// Remove forgets one learned template and reports whether the ID was known.
// A later line of the same shape is learned again as a new template; a line
// that first taught the removed template gets the same ID back, since IDs are
// derived from the line's tokens.
func (m *Miner) Remove(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	cluster, ok := m.clusters[id]
	if !ok {
		return false
	}
	delete(m.clusters, id)
	m.unfile(cluster)
	return true
}

// unfile takes a template out of the tree. Its leaf is found from its leading
// tokens, which merging never changes; the walk covers a template whose
// tokens no longer lead to the leaf it was filed under. Under MaxClusters the
// branch left with no template is removed.
func (m *Miner) unfile(cluster *Cluster) {
	m.unfileKeeping(cluster)
}

func (m *Miner) unfileKeeping(cluster *Cluster, keep ...*node) {
	root := m.tree[len(cluster.Tokens)]
	if m.maxClusters == 0 {
		if leaf := m.descend(cluster.Tokens, false); leaf != nil && removeFromLeaf(leaf, cluster) {
			return
		}
		if root != nil {
			removeFromTree(root, cluster)
		}
		return
	}
	if root == nil {
		return
	}
	if !m.removeOnPath(root, cluster, keep) && !removeAndPrune(root, cluster, keep) {
		return
	}
	if root.empty() && !slices.Contains(keep, root) {
		delete(m.tree, len(cluster.Tokens))
	}
}

func (n *node) empty() bool { return len(n.clusters) == 0 && len(n.children) == 0 }

func removeFromLeaf(n *node, cluster *Cluster) bool {
	index := slices.Index(n.clusters, cluster)
	if index < 0 {
		return false
	}
	n.clusters = slices.Delete(n.clusters, index, index+1)
	return true
}

func removeFromTree(n *node, cluster *Cluster) bool {
	if removeFromLeaf(n, cluster) {
		return true
	}
	for _, child := range n.children {
		if removeFromTree(child, cluster) {
			return true
		}
	}
	return false
}

// removeOnPath removes cluster from the leaf its tokens lead to and drops the
// nodes of that path left empty, except the nodes in keep. It reports false
// when the template is not filed there, such as when a node filled up after
// it was filed.
func (m *Miner) removeOnPath(root *node, cluster *Cluster, keep []*node) bool {
	path := []*node{root}
	keys := []string{}
	n := root
	for i := 0; i < m.depth && i < len(cluster.Tokens); i++ {
		key := cluster.Tokens[i]
		if isWildcard(key) || m.isVariable(key) {
			key = "<*>"
		}
		child := n.children[key]
		if child == nil {
			return false
		}
		path, keys = append(path, child), append(keys, key)
		n = child
	}
	if !removeFromLeaf(n, cluster) {
		return false
	}
	for i := len(keys) - 1; i >= 0; i-- {
		child := path[i+1]
		if !child.empty() || slices.Contains(keep, child) {
			break
		}
		delete(path[i].children, keys[i])
	}
	return true
}

// removeAndPrune removes cluster from the subtree under n and drops every
// child left empty on the way back up, except the nodes in keep.
func removeAndPrune(n *node, cluster *Cluster, keep []*node) bool {
	if removeFromLeaf(n, cluster) {
		return true
	}
	for key, child := range n.children {
		if removeAndPrune(child, cluster, keep) {
			if child.empty() && !slices.Contains(keep, child) {
				delete(n.children, key)
			}
			return true
		}
	}
	return false
}

// Reset forgets every learned drain cluster and the whole bucket tree so the
// next Cluster call starts from an empty model. It pairs with the catalog
// "clear all" admin action: clearing the catalog alone leaves the miner
// remembering pre-reset templates (it would report recurring lines as already
// known), so mining only truly restarts from scratch once the miner is reset
// too. Config (thresholds, depth) is preserved.
func (m *Miner) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tree = make(map[int]*node)
	m.clusters = make(map[string]*Cluster)
}

// descend walks (and lazily builds) the bucket tree to a leaf.
func (m *Miner) descend(tokens []string, create bool) *node {
	n := m.tree[len(tokens)]
	if n == nil {
		if !create {
			return nil
		}
		n = &node{children: make(map[string]*node)}
		m.tree[len(tokens)] = n
	}
	for i := 0; i < m.depth && i < len(tokens); i++ {
		key := tokens[i]
		if isWildcard(key) || m.isVariable(key) {
			key = "<*>"
		}
		child := n.children[key]
		if child == nil && m.maxNodeChildren > 0 && key != "<*>" && (n.overflowed || len(n.children) >= m.maxNodeChildren) {
			// A full node sends new keys down its wildcard child, so no
			// node holds more than the bound plus one. It keeps doing so
			// once pruning frees room, or a line that reached a template
			// through the wildcard child would mint it again elsewhere.
			if create {
				n.overflowed = true
			}
			key = "<*>"
			child = n.children[key]
		}
		if child == nil {
			if !create {
				return n
			}
			child = &node{children: make(map[string]*node)}
			n.children[key] = child
		}
		n = child
	}
	return n
}

// matchingLeaf walks from n, at token i, to a leaf holding a template the
// tokens match at or above the threshold, without building anything. At
// each node the literal child is tried first, then the wildcard child, so
// a line reaches a template filed under the wildcard even where a literal
// branch for its key is missing or holds no match. The search visits at
// most two children per level, so at most 2^depth leaves.
func (m *Miner) matchingLeaf(n *node, tokens []string, i int) *node {
	if i >= m.depth || i >= len(tokens) {
		for _, c := range n.clusters {
			if tokenSimilarity(c.Tokens, tokens) >= m.similarityThreshold {
				return n
			}
		}
		return nil
	}
	key := tokens[i]
	if isWildcard(key) || m.isVariable(key) {
		key = "<*>"
	}
	if child := n.children[key]; child != nil {
		if leaf := m.matchingLeaf(child, tokens, i+1); leaf != nil {
			return leaf
		}
	}
	if key != "<*>" {
		if wildcard := n.children["<*>"]; wildcard != nil {
			return m.matchingLeaf(wildcard, tokens, i+1)
		}
	}
	return nil
}

// indexCluster places an existing cluster into the tree (used by AddCluster).
func (m *Miner) indexCluster(c *Cluster) {
	leaf := m.descend(c.Tokens, true)
	leaf.clusters = append(leaf.clusters, c)
}

// -----------------------------------------------------------------------------
// Tokenization & similarity helpers
// -----------------------------------------------------------------------------

// Variable detectors used during tokenization. Anything matching becomes <*>.
var (
	reNumber   = regexp.MustCompile(`^[\-+]?[0-9]+(\.[0-9]+)?$`)
	reHex      = regexp.MustCompile(`^0x[0-9a-fA-F]+$`)
	reUUID     = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	reIPv4     = regexp.MustCompile(`^(\d{1,3}\.){3}\d{1,3}(:\d+)?$`)
	reLong     = regexp.MustCompile(`^[A-Fa-f0-9]{16,}$`) // long hashes / IDs
	reAlphaNum = regexp.MustCompile(`^[A-Za-z0-9_./:\-]+$`)
	// REDACTED tokens emitted by the redactor are treated as wildcards.
	reRedacted = regexp.MustCompile(`^<REDACTED:[^>]+>$`)

	// Timestamp / date / time detectors. Log timestamps are pure digits glued
	// by `-`, `:`, `.` or `,` with NO letter, so neither reNumber (has
	// separators) nor reAlphaNum (needs a letter) blanks them — every distinct
	// timestamp would otherwise become its own literal token and route to its
	// own drain-tree branch, exploding one line shape into thousands of
	// near-identical templates. Blanking them to <*> collapses those back to a
	// single pattern. The shapes are kept STRICT (fully anchored, fixed field
	// widths) so an ordinary hyphenated word, a bare year, or a dotted version
	// (`1.2.3`) is never mistaken for a timestamp.
	//
	//   reDate  — ISO calendar date: 2026-07-01
	//   reClock — wall-clock time HH:MM:SS with an OPTIONAL fractional part
	//             separated by `.`, `,` OR `:` (11:21:55, 11:21:55.471,
	//             11:21:55,471, 11:21:55:471).
	//   reISO8601 — combined date+time in ONE token (T-separated, since a space
	//             would have split it): 2026-07-01T11:21:55, with optional
	//             fractional seconds and an optional Z / ±HH:MM zone.
	reDate    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	reClock   = regexp.MustCompile(`^\d{2}:\d{2}:\d{2}([.,:]\d{1,9})?$`)
	reISO8601 = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}([.,]\d{1,9})?(Z|[+-]\d{2}:\d{2})?$`)
)

// Tokenize splits a line the way a Miner with default options does and
// replaces variable-looking tokens with `<*>`.
func Tokenize(s string) []string { return tokenize(s, false) }

func (m *Miner) tokenize(s string) []string { return tokenize(s, m.digitsAreVariables) }

func (m *Miner) isVariable(t string) bool { return isVariable(t, m.digitsAreVariables) }

// tokenize splits on whitespace and a small set of delimiters that frequently
// glue variables to keywords (`=`, `:`, `,`, parens, brackets) and replaces
// variable-looking tokens with `<*>`.
func tokenize(s string, digits bool) []string {
	if s == "" {
		return nil
	}
	s = stripControlChars(s)
	// Insert spaces around common delimiters so the splitter sees them.
	for _, d := range []string{"=", ",", "(", ")", "[", "]", "{", "}", "\""} {
		s = strings.ReplaceAll(s, d, " "+d+" ")
	}
	raw := strings.Fields(s)
	out := make([]string, 0, len(raw))
	for _, t := range raw {
		if isVariable(t, digits) {
			out = append(out, "<*>")
			continue
		}
		out = append(out, t)
	}
	return out
}

// stripControlChars normalizes whitespace before pattern mining — collapses
// runs of whitespace and removes common log noise so structurally-identical
// messages don't end up in different clusters because of formatting.
func stripControlChars(s string) string {
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	// collapse runs of spaces
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	return strings.TrimSpace(s)
}

func isVariable(t string, digits bool) bool {
	if t == "" {
		return false
	}
	if reRedacted.MatchString(t) {
		return true
	}
	if digits && hasDigit(t) {
		return true
	}
	if reNumber.MatchString(t) || reHex.MatchString(t) || reUUID.MatchString(t) ||
		reIPv4.MatchString(t) || reLong.MatchString(t) {
		return true
	}
	// Timestamps: bare date, wall-clock time (with the colon/dot/comma millis
	// variants), or a combined ISO8601 token. Checked before the alnum rule so
	// a strict timestamp shape wins on its own terms.
	if reDate.MatchString(t) || reClock.MatchString(t) || reISO8601.MatchString(t) {
		return true
	}
	if reAlphaNum.MatchString(t) && hasLetter(t) && hasDigit(t) {
		return true
	}
	return false
}

func hasLetter(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') {
			return true
		}
	}
	return false
}

func hasDigit(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			return true
		}
	}
	return false
}

func isWildcard(t string) bool { return t == "<*>" }

// tokenSimilarity returns the fraction of positions where two token slices
// of equal length agree (wildcards count as a match against anything).
func tokenSimilarity(a, b []string) float64 {
	if len(a) != len(b) || len(a) == 0 {
		return 0
	}
	matches := 0
	for i := range a {
		if a[i] == b[i] || isWildcard(a[i]) || isWildcard(b[i]) {
			matches++
		}
	}
	return float64(matches) / float64(len(a))
}

// mergeTemplates returns a new template where positions that disagree become
// `<*>`. Length must match; caller guarantees this via the bucket tree.
func mergeTemplates(existing, incoming []string) []string {
	out := make([]string, len(existing))
	for i := range existing {
		if existing[i] == incoming[i] {
			out[i] = existing[i]
		} else {
			out[i] = "<*>"
		}
	}
	return out
}

// newPatternID derives a stable-ish ID for a freshly-minted cluster from the
// initial token list. Stability isn't required (the catalog stores it), but a
// content-derived ID makes catalog diffs easier to read across runs.
func newPatternID(tokens []string) string {
	sum := sha256.Sum256([]byte(strings.Join(tokens, " ")))
	return "p-" + hex.EncodeToString(sum[:])[:12]
}
