package optin

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Readers that ask together share one read; a read within maxAge is used
// as is; a failed read leaves the last status in place; maxAge zero always
// reads.
func TestResolverSharesOneReadPerAccount(t *testing.T) {
	resolver := NewResolver()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var reads atomic.Int64
	release := make(chan struct{})
	read := func(context.Context) ([]Region, error) {
		reads.Add(1)
		<-release
		return []Region{{Name: "us-east-1", Status: "opt-in-not-required"}, {Name: "af-south-1", Status: "NOT-OPTED-IN"}}, nil
	}
	var group sync.WaitGroup
	for range 3 {
		group.Add(1)
		go func() {
			defer group.Done()
			status, _, err := resolver.Read(context.Background(), "111122223333", at, time.Minute, read)
			if err != nil || !status.Off("af-south-1") || status.Off("us-east-1") {
				t.Errorf("status = %+v, %v", status, err)
			}
		}()
	}
	close(release)
	group.Wait()
	if got := reads.Load(); got != 1 {
		t.Fatalf("three readers made %d reads, want 1", got)
	}
	failing := func(context.Context) ([]Region, error) { reads.Add(1); return nil, errors.New("denied") }
	if _, readNow, err := resolver.Read(context.Background(), "111122223333", at.Add(2*time.Minute), time.Minute, failing); err == nil || !readNow {
		t.Fatalf("an expired status was not read again: read %v, err %v", readNow, err)
	}
	if last, ok := resolver.Last("111122223333"); !ok || !last.Off("af-south-1") || !last.ReadAt.Equal(at) {
		t.Fatalf("a failed read changed the last status: %+v %v", last, ok)
	}
	if _, readNow, _ := resolver.Read(context.Background(), "111122223333", at, 0, failing); !readNow {
		t.Fatal("maxAge zero used the stored status")
	}
	if _, ok := resolver.Last("444455556666"); ok {
		t.Fatal("an account never read has a status")
	}
}
