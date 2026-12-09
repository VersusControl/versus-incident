package kubernetes

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/storage"
)

// A cluster rejects its credential long enough for the recovery backoff to
// reach its longest step. The user then restores a working credential and
// reads the cluster list again, as the Retry button does. The next read
// starts a rebuild at once, the backoff the rejected credential earned does
// not hold up the first sync, and the list never says the cluster did not
// respond while it recovers.
func TestRestoredCredentialRecoversPromptlyAfterALongRejection(t *testing.T) {
	fixture := newFakeCluster(t, "first-token", "api")
	credential := &flexibleCredential{token: "first-token"}
	fleet := newBootFleet(t, "default", storage.NewMemory(), "boot")
	cluster := fleet.add("revocable", fixture, credential, 0)
	fleet.start()
	var last []ClusterSummary
	eventually(t, "the first sync", func() bool {
		last = fleet.registry.Summaries(t.Context(), "default", nil)
		return len(last) == 1 && last[0].Error == nil && last[0].Health != "syncing"
	})
	fixture.rotateToken("second-token")
	eventually(t, "the list to show the rejected credential", func() bool {
		last = fleet.registry.Summaries(t.Context(), "default", nil)
		return len(last) == 1 && last[0].Health == HealthCredentialRejected
	})
	// The state a minute of rejected attempts leaves behind: the longest
	// backoff step, its next attempt far away.
	recovery := cluster.service.recovery
	recovery.mu.Lock()
	recovery.failures = 7
	recovery.next = time.Now().Add(time.Hour)
	for _, scope := range recovery.scopes {
		scope.next = recovery.next
	}
	recovery.mu.Unlock()

	credential.rotate("second-token")
	restored := time.Now()
	var shown []string
	read := func() ClusterSummary {
		last = fleet.registry.Summaries(t.Context(), "default", nil)
		if len(last) != 1 {
			t.Fatalf("the list answered %d clusters", len(last))
		}
		code := ""
		if last[0].Error != nil {
			code = last[0].Error.Code
		}
		if shown == nil || shown[len(shown)-1] != last[0].Health+"/"+code {
			shown = append(shown, last[0].Health+"/"+code)
		}
		return last[0]
	}
	eventually(t, "the restored credential to bring the cluster back", func() bool {
		summary := read()
		return summary.Error == nil && summary.Health != "syncing"
	})
	t.Logf("recovered %s after the credential was restored, through %v", time.Since(restored).Round(time.Millisecond), shown)
	for _, state := range shown {
		if state == "unreachable/connector_unreachable" || state == "unreachable/" {
			t.Fatalf("while recovering the list said the cluster did not respond: %v", shown)
		}
	}
}

// The first sync with a restored credential reads as syncing while it is
// under way. Any other failed read keeps its own answer: a cluster that
// stopped answering is unreachable, whatever credential it rejected before.
func TestSummaryWhileRecoveringIsSyncingOnlyWhileTheFirstLoadRuns(t *testing.T) {
	info := ClusterInfo{ID: "revocable"}
	unreachable := ClusterSummary{ClusterInfo: info, Health: "unreachable", Sync: SyncStatus{State: "unavailable"}, Error: &ErrorDetail{Code: "connector_unreachable"}}
	if got := summaryWhileRecovering(unreachable, &inventoryNotReadyError{}, true); got.Health != "syncing" || got.Sync.State != "syncing" || got.Error != nil || got.ID != "revocable" {
		t.Fatalf("a first load under way answered %+v, want syncing", got)
	}
	for _, readErr := range []error{ErrClusterUnavailable, context.DeadlineExceeded, nil} {
		if got := summaryWhileRecovering(unreachable, readErr, true); got.Health != "unreachable" || got.Error == nil || got.Error.Code != "connector_unreachable" {
			t.Fatalf("a read that failed with %v answered %+v, want unreachable", readErr, got)
		}
	}
	if got := summaryWhileRecovering(unreachable, ErrInventoryNotReady, false); got.Health != "unreachable" {
		t.Fatalf("a failed read with no rejection answered %+v, want unreachable", got)
	}
}

// The restored credential passes its check, and the API server stops
// answering right after. Once the first sync fails, the list says the
// cluster is unreachable; it does not keep saying a first sync is under way.
func TestRestoredCredentialOnAServerThatThenFailsIsUnreachable(t *testing.T) {
	fixture := newFakeCluster(t, "first-token", "api")
	credential := &flexibleCredential{token: "first-token"}
	fleet := newBootFleet(t, "default", storage.NewMemory(), "boot")
	fleet.add("revocable", fixture, credential, 0)
	fleet.start()
	eventually(t, "the first sync", func() bool {
		last := fleet.registry.Summaries(t.Context(), "default", nil)
		return len(last) == 1 && last[0].Error == nil && last[0].Health != "syncing"
	})
	fixture.rotateToken("second-token")
	eventually(t, "the list to show the rejected credential", func() bool {
		last := fleet.registry.Summaries(t.Context(), "default", nil)
		return len(last) == 1 && last[0].Health == HealthCredentialRejected
	})
	// The probe of the restored credential passes; every request after it
	// fails as a server that stopped answering does.
	var down atomic.Bool
	fixture.mu.Lock()
	fixture.answer = func(request *http.Request) int {
		if down.Load() {
			return http.StatusServiceUnavailable
		}
		if request.Header.Get("Authorization") == "Bearer second-token" && request.URL.Query().Get("limit") == "1" {
			down.Store(true)
		}
		return 0
	}
	fixture.mu.Unlock()
	credential.rotate("second-token")
	eventually(t, "the list to say the cluster is unreachable", func() bool {
		last := fleet.registry.Summaries(t.Context(), "default", nil)
		return len(last) == 1 && down.Load() && last[0].Health == "unreachable" && last[0].Error != nil && last[0].Error.Code == "connector_unreachable"
	})
}

// A credential that passes its check and is then rejected on every read
// keeps backing off: the passed check ends the current wait, but not the
// failure count, so each failure after it waits longer than the first step.
func TestAcceptedThenRejectedCredentialKeepsBackingOff(t *testing.T) {
	recovery := &clusterRecovery{}
	for range 5 {
		recovery.failed(ErrUnauthorized, nil, "default")
		recovery.mu.Lock()
		recovery.next = time.Time{}
		recovery.mu.Unlock()
	}
	for cycle := range 3 {
		recovery.mu.Lock()
		failures := recovery.failures
		recovery.mu.Unlock()
		recovery.credentialAccepted()
		if deadline := recovery.deadline(); !deadline.IsZero() {
			t.Fatalf("cycle %d: the passed check left the wait in place until %s", cycle, deadline)
		}
		before := time.Now()
		recovery.failed(ErrUnauthorized, nil, "default")
		wait := recovery.deadline().Sub(before)
		recovery.mu.Lock()
		grown := recovery.failures > failures
		recovery.mu.Unlock()
		if wait <= 2*time.Second || !grown {
			t.Fatalf("cycle %d: a rejection after a passed check waits %s and grew the count: %v; want a backoff past the first step that keeps growing", cycle, wait, grown)
		}
	}
}

// An EKS-style source mints a new token on every refresh, and the cluster
// rejects each one. Eight readers poll the cluster list through 20 seconds
// of the recovery clock. Early rebuilds double their spacing, so the window
// holds at most five of them (at 0, 1, 3, 7 and 15 seconds), not one a
// second.
func TestEarlyRebuildsOfAMintingSourceDoubleTheirSpacing(t *testing.T) {
	sts := newCallerSTS(t, "production")
	var minted atomic.Int64
	fixture := newFakeCluster(t, "a-token-this-cluster-never-issued", "api")
	fleet := newBootFleet(t, "default", storage.NewMemory(), "boot")
	source := &eksCredentialSource{expiringBearerSource: &expiringBearerSource{now: time.Now, skew: time.Minute, refresh: func(context.Context) (string, time.Time, error) {
		caller := awsCaller{account: "111122223333", role: "reader", session: fmt.Sprintf("s%d", minted.Add(1)), group: "readers"}
		return strings.TrimPrefix(sts.bearer(caller), "Bearer "), time.Now().Add(15 * time.Minute), nil
	}}, identity: newEKSIdentityVerifier(sts.server.URL, "production", sts.server.Client())}
	cluster := fleet.add("rejected", fixture, source, 0)
	fleet.start()
	recovery := cluster.service.recovery
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	recovery.mu.Lock()
	recovery.clock = func() time.Time { return time.Unix(0, clock.Load()) }
	recovery.mu.Unlock()
	eventually(t, "the rejection to be recorded", func() bool {
		recovery.mu.Lock()
		defer recovery.mu.Unlock()
		scope := recovery.scopes["default"]
		return scope != nil && scope.denied
	})
	// Only early rebuilds may run in the window: the regular attempt is an
	// hour away.
	recovery.mu.Lock()
	recovery.next = time.Now().Add(time.Hour)
	recovery.mu.Unlock()
	client := cluster.service.client
	rebuilds := func() uint64 { return client.authGeneration.Load() - client.authRejections.Load() }
	idle := func() {
		eventually(t, "the early rebuild to end", func() bool { return !recovery.attemptInFlight() })
	}
	idle()
	start := rebuilds()
	for range 20 {
		clock.Store(clock.Load() + int64(time.Second))
		for range 3 {
			var readers sync.WaitGroup
			for range 8 {
				readers.Add(1)
				go func() { defer readers.Done(); fleet.registry.Summaries(t.Context(), "default", nil) }()
			}
			readers.Wait()
			idle()
		}
	}
	count := rebuilds() - start
	if count == 0 || count > 5 {
		t.Fatalf("eight readers over 20 s of a rejected minting source started %d early rebuilds, want 1 to 5", count)
	}
	t.Logf("early rebuilds in the window: %d", count)
}

// A passed credential check ends the current wait but never the early
// rebuild spacing, so a credential that flaps between passing its check and
// failing cannot shorten it. Only a publication resets the spacing.
func TestEarlyRebuildSpacingSurvivesAPassedCheckAndResetsOnPublication(t *testing.T) {
	recovery := &clusterRecovery{}
	now := time.Now()
	held := [32]byte{1}
	for position := range 3 {
		if !recovery.takeEarlyAttempt(now, [32]byte{byte(position + 2)}, held) {
			t.Fatalf("early rebuild %d was refused", position)
		}
	}
	recovery.credentialAccepted()
	recovery.mu.Lock()
	step, next := recovery.earlyStep, recovery.earlyNextAt
	recovery.mu.Unlock()
	if step != 8*time.Second || !next.Equal(now.Add(4*time.Second)) {
		t.Fatalf("after three early rebuilds and a passed check: step %s next in %s, want 8s and 4s", step, next.Sub(now))
	}
	if recovery.earlyCheckDue(now.Add(3 * time.Second)) {
		t.Fatal("an early check ran before the spacing ended")
	}
	recovery.mu.Lock()
	recovery.recovered()
	step = recovery.earlyStep
	recovery.mu.Unlock()
	if step != 0 || !recovery.earlyCheckDue(now) {
		t.Fatalf("a publication left the spacing at %s", step)
	}
}
