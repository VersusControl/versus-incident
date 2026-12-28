package storage

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/VersusControl/versus-incident/pkg/safego"
)

// inventoryReadMerge joins page reads of one scope's inventory that overlap.
// A cold start can send many pages for the same cluster at once, each with an
// empty cache; one full read answers all of them.
type inventoryReadMerge struct {
	mu    sync.Mutex
	calls map[string]*inventoryReadCall
	// reads counts the database reads the merged path made, and callers
	// the page reads it answered or is answering.
	reads, callers atomic.Int64
}

type inventoryReadCall struct {
	done  chan struct{}
	read  KubernetesInventoryRead
	found bool
	err   error
}

// readInventoryMerged answers a page read from the one database read in flight
// for the same scope and starting point, or starts it. The read runs on its
// own, bounded by the blob operation limit, so a caller that gives up does not
// end it for the others; each caller still stops waiting when its own context
// ends. Every caller gets its own copy of the row list; the row data is only
// read.
func (p *postgresProvider) readInventoryMerged(ctx context.Context, scope KubernetesInventoryScope, since int64) (KubernetesInventoryRead, bool, error) {
	key := scope.OrgID + "\x00" + scope.ClusterID + "\x00" + strconv.FormatInt(since, 10)
	merge := &p.inventoryReads
	merge.mu.Lock()
	call, running := merge.calls[key]
	if !running {
		if merge.calls == nil {
			merge.calls = map[string]*inventoryReadCall{}
		}
		call = &inventoryReadCall{done: make(chan struct{})}
		merge.calls[key] = call
		safego.Go("kubernetes inventory read", func() {
			merge.reads.Add(1)
			call.err = safego.Call("kubernetes inventory read", func() (err error) {
				call.read, call.found, err = p.readKubernetesInventory(context.WithoutCancel(ctx), scope, since)
				return err
			})
			merge.mu.Lock()
			delete(merge.calls, key)
			merge.mu.Unlock()
			close(call.done)
		})
	}
	merge.mu.Unlock()
	merge.callers.Add(1)
	select {
	case <-call.done:
	case <-ctx.Done():
		return KubernetesInventoryRead{}, false, ctx.Err()
	}
	read := call.read
	read.Rows = append([]KubernetesInventoryRow(nil), call.read.Rows...)
	return read, call.found, call.err
}
