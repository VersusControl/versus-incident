package storage_test

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

// followerContent is what generation g of the follower test holds: object i
// is absent from every seventh generation, offset by i, and its value moves
// every (i%3)+1 generations, so each publish adds, changes, keeps and removes
// rows.
func followerContent(objects, generation int) map[string]string {
	content := map[string]string{}
	if generation == 0 {
		return content
	}
	for i := range objects {
		if i%7 == generation%7 {
			continue
		}
		content["object-"+strconv.Itoa(i)] = "v" + strconv.Itoa(generation/(i%3+1))
	}
	return content
}

// followerChanges is the publish that turns before into after: a row for
// each added or changed object and a removal for each one gone.
func followerChanges(before, after map[string]string) []storage.KubernetesInventoryRow {
	var rows []storage.KubernetesInventoryRow
	for key, value := range after {
		if before[key] != value {
			rows = append(rows, row(0, "", key, value))
		}
	}
	for key := range before {
		if _, kept := after[key]; !kept {
			rows = append(rows, removed(0, "", key))
		}
	}
	return rows
}

// A follower that applies deltas while the owner publishes only ever holds a
// whole published generation: after each read, what it holds is exactly the
// generation its head names. With removed rows kept, it reads changes; with
// removed rows purged at every publish, a follower left behind the purge is
// sent to a full read and still ends up whole.
func TestKubernetesInventoryFollowerReadingDeltasHoldsWholeGenerations(t *testing.T) {
	for _, age := range []time.Duration{time.Hour, 0} {
		t.Run("tombstone age "+age.String(), func(t *testing.T) {
			inventoryBackends(t, func(t *testing.T, provider storage.Provider) {
				fixture := newInventoryFixture(t, provider)
				const objects, publishes = 120, 60
				var wait sync.WaitGroup
				done := make(chan struct{})
				failures := make(chan string, 2)
				fail := func(format string, args ...any) {
					select {
					case failures <- fmt.Sprintf(format, args...):
					default:
					}
				}
				fixture.mustPublish(0, "g1", age, followerChanges(nil, followerContent(objects, 1))...)

				// follow applies one read to held and checks the result is
				// the generation the read's head names.
				follow := func(held map[string]string, since int64) (map[string]string, int64, bool, error) {
					read, found, err := fixture.store.ReadKubernetesInventory(context.Background(), fixture.scope, since)
					if err != nil || !found {
						return nil, 0, false, fmt.Errorf("read since %d: found=%v err=%v", since, found, err)
					}
					if read.Full {
						held = map[string]string{}
					} else {
						held = maps.Clone(held)
					}
					for _, got := range read.Rows {
						if !read.Full && (got.Seq <= since || got.Seq > read.Head.Seq) {
							return nil, 0, false, fmt.Errorf("delta since %d to %d holds row %s written at %d", since, read.Head.Seq, got.Key, got.Seq)
						}
						if got.Data == nil {
							delete(held, got.Key)
						} else {
							held[got.Key] = string(got.Data)
						}
					}
					generation := int(read.Head.Seq)
					if read.Head.Revision != "g"+strconv.Itoa(generation) || string(read.Head.Header) != `{"revision":"g`+strconv.Itoa(generation)+`"}` {
						return nil, 0, false, fmt.Errorf("head seq %d names revision %s and header %s", read.Head.Seq, read.Head.Revision, read.Head.Header)
					}
					if want := followerContent(objects, generation); !maps.Equal(held, want) {
						return nil, 0, false, fmt.Errorf("after a read since %d (full %v) the follower holds a mix at seq %d: %d rows, want %d", since, read.Full, read.Head.Seq, len(held), len(want))
					}
					return held, read.Head.Seq, read.Full, nil
				}

				wait.Add(1)
				go func() {
					defer wait.Done()
					held, seq := map[string]string{}, int64(0)
					for {
						select {
						case <-done:
							return
						default:
						}
						next, at, _, err := follow(held, seq)
						if err != nil {
							fail("follower: %v", err)
							return
						}
						held, seq = next, at
					}
				}()
				for generation := 2; generation <= publishes; generation++ {
					rows := followerChanges(followerContent(objects, generation-1), followerContent(objects, generation))
					if _, err := fixture.publish(int64(generation-1), "g"+strconv.Itoa(generation), age, rows...); err != nil {
						fail("publish g%d: %v", generation, err)
						break
					}
				}
				close(done)
				wait.Wait()
				select {
				case failure := <-failures:
					t.Fatal(failure)
				default:
				}

				// One publish after a follower caught up is read as a change
				// while removed rows are kept, and in full only when they
				// were purged before the follower's seq.
				held, seq, _, err := follow(nil, 0)
				if err != nil {
					t.Fatal(err)
				}
				fixture.mustPublish(seq, "g"+strconv.Itoa(int(seq)+1), age, followerChanges(followerContent(objects, int(seq)), followerContent(objects, int(seq)+1))...)
				if _, _, full, err := follow(held, seq); err != nil || full {
					t.Fatalf("a follower one publish behind: full=%v err=%v", full, err)
				}
				// A follower three publishes behind reads changes while
				// removed rows are kept. With none kept, the removals it
				// missed were purged, so it must read everything again.
				held, seq, _, err = follow(nil, 0)
				if err != nil {
					t.Fatal(err)
				}
				for generation := int(seq) + 1; generation <= int(seq)+3; generation++ {
					fixture.mustPublish(int64(generation-1), "g"+strconv.Itoa(generation), age, followerChanges(followerContent(objects, generation-1), followerContent(objects, generation))...)
				}
				if _, _, full, err := follow(held, seq); err != nil || full != (age == 0) {
					t.Fatalf("a follower three publishes behind with removals kept for %s: full=%v err=%v", age, full, err)
				}
			})
		})
	}
}
