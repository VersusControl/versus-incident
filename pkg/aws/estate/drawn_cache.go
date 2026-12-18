package estate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"

	"github.com/VersusControl/versus-incident/pkg/aws/graph"
	"github.com/VersusControl/versus-incident/pkg/aws/grouping"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// drawnCacheSize bounds each build cache: one entry per scope in use (a
// Region and the connected accounts), the least recently used dropped
// first. A newer build for a scope replaces the scope's older one at once,
// so superseded generations are never held.
const drawnCacheSize = 2

// keptBuild is the resources one read keeps: the connected accounts'
// reads in one Region. It is shared by every request that reads the same
// generations under the same allowlist, and nobody changes it.
type keptBuild struct {
	kept []model.Resource
}

// drawnBuild is the graph and the groups built over one keptBuild, with
// the lookups taken from them. Shared, and never changed.
type drawnBuild struct {
	graph     graph.Graph
	nodeIndex map[string]graph.Node
	groups    grouping.Result
	resources map[string]int
}

// buildCache keeps the last few builds by key. Keys name everything a
// build is made from, read from the shared stores, so a commit, a label or
// correction change, or an allowlist change on any replica is a new key.
type buildCache[T any] struct {
	mu      sync.Mutex
	order   []string
	entries map[string]*T
	// scopes names each entry's scope, the key without the generations.
	scopes map[string]string
	// building holds the builds under way: a request that misses while
	// one runs waits for it rather than building the same thing again,
	// so a commit makes one build however many pages open at once.
	building map[string]*pendingBuild[T]
	// builds counts the builds made, and joined, when set, hears of each
	// request that waits for a build under way: both for tests.
	builds int
	joined chan<- struct{}
}

type pendingBuild[T any] struct {
	done  chan struct{}
	value *T
	err   error
}

func newBuildCache[T any]() *buildCache[T] {
	return &buildCache[T]{entries: map[string]*T{}, scopes: map[string]string{}, building: map[string]*pendingBuild[T]{}}
}

// get answers the build under key, making it with build on a miss, once
// for every request that misses at the same time. scope names what the
// key is built for without its generations: a new build for a scope
// drops the scope's older ones.
func (cache *buildCache[T]) get(key, scope string, build func() (*T, error)) (*T, error) {
	if key == "" {
		// No key names the build: it is the caller's alone.
		return build()
	}
	cache.mu.Lock()
	if found, ok := cache.entries[key]; ok {
		cache.touchLocked(key)
		cache.mu.Unlock()
		return found, nil
	}
	if pending, ok := cache.building[key]; ok {
		if cache.joined != nil {
			cache.joined <- struct{}{}
		}
		cache.mu.Unlock()
		<-pending.done
		return pending.value, pending.err
	}
	pending := &pendingBuild[T]{done: make(chan struct{}), err: errBuildAborted}
	cache.building[key] = pending
	cache.mu.Unlock()
	// The waiters are released however the build ends, a panic included.
	defer func() {
		cache.mu.Lock()
		defer cache.mu.Unlock()
		delete(cache.building, key)
		close(pending.done)
		if pending.err == nil {
			cache.builds++
			for _, old := range append([]string(nil), cache.order...) {
				if cache.scopes[old] == scope {
					cache.dropLocked(old)
				}
			}
			cache.entries[key], cache.scopes[key] = pending.value, scope
			cache.order = append(cache.order, key)
			for len(cache.order) > drawnCacheSize {
				cache.dropLocked(cache.order[0])
			}
		}
	}()
	pending.value, pending.err = build()
	if pending.err != nil {
		// A failed build has no value: waiters get the error alone.
		pending.value = nil
		return nil, pending.err
	}
	return pending.value, nil
}

// errBuildAborted is what requests waiting for a build get when it ended
// without an answer.
var errBuildAborted = errors.New("estate: build did not finish")

func (cache *buildCache[T]) dropLocked(key string) {
	delete(cache.entries, key)
	delete(cache.scopes, key)
	for position, existing := range cache.order {
		if existing == key {
			cache.order = append(cache.order[:position:position], cache.order[position+1:]...)
			return
		}
	}
}

func (cache *buildCache[T]) touchLocked(key string) {
	for position, existing := range cache.order {
		if existing == key {
			cache.order = append(append(cache.order[:position:position], cache.order[position+1:]...), key)
			return
		}
	}
}

// buildKey names a build by everything it is made from.
func buildKey(parts ...any) string {
	encoded, err := json.Marshal(parts)
	if err != nil {
		// Every part is plain data; an unencodable one never shares.
		return ""
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}
