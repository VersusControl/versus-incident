package kubernetes

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"testing"
)

// manyEventNamespaces builds more namespaces than one read takes, three
// Warning events in each, and enough events in the last namespace one read
// takes for that read to reach its item limit.
func manyEventNamespaces() ([]string, map[string][]string) {
	namespaces := make([]string, systemReadNamespacesPerCall+10)
	events := map[string][]string{}
	for index := range namespaces {
		namespaces[index] = fmt.Sprintf("team-%03d", index)
		events[namespaces[index]] = warningMessages(3)
	}
	events[namespaces[systemReadNamespacesPerCall-1]] = warningMessages(systemEventItems)
	return namespaces, events
}

// firstEventList is the first namespace event list a read asked for, from
// the requests the fake API server saw since before.
func firstEventList(t *testing.T, kube *systemReadsKube, before int) string {
	t.Helper()
	lists := kube.eventListPaths()[before:]
	if len(lists) == 0 {
		t.Fatal("the read asked for no event list")
	}
	return lists[0]
}

// On a cluster with more events than one read returns, a namespace whose
// list fails does not move where the next read starts: every read starts at
// the same namespace, so the caller keeps seeing the same events, and the
// read after the namespace recovers starts there too.
func TestSystemReadsWarningEventsKeepTheirStartAcrossAFailedNamespace(t *testing.T) {
	namespaces, events := manyEventNamespaces()
	failing := "/api/v1/namespaces/" + namespaces[10] + "/events"
	fixture := newSystemReadsFixture(t, metricsOn(namespaces, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = events
		kube.statusFor = map[string]int{failing: http.StatusInternalServerError}
	})
	const wantFirst = "/api/v1/namespaces/team-000/events"
	var first []string
	for read := range 3 {
		before := len(fixture.kube.eventListPaths())
		list, err := fixture.reads.WarningEvents(t.Context(), "prod")
		if err != nil {
			t.Fatalf("read %d: %v", read, err)
		}
		if list.NamespacesFailed != 1 || !list.Truncated || len(list.Events) != systemEventItems {
			t.Fatalf("read %d: %d events, failed=%d, truncated=%v; want %d, one failed namespace, cut at the limit", read, len(list.Events), list.NamespacesFailed, list.Truncated, systemEventItems)
		}
		if got := firstEventList(t, fixture.kube, before); got != wantFirst {
			t.Fatalf("read %d started at %s, want %s", read, got, wantFirst)
		}
		if read == 0 {
			first = eventKeys(list)
		} else if !slices.Equal(eventKeys(list), first) {
			t.Fatalf("read %d returned other events, or another order, than the first read", read)
		}
	}
	// The namespace recovers: the next read still starts at the same place
	// and now carries its events as well.
	fixture.kube.mu.Lock()
	fixture.kube.statusFor = nil
	fixture.kube.mu.Unlock()
	before := len(fixture.kube.eventListPaths())
	list, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if err != nil || list.NamespacesFailed != 0 {
		t.Fatalf("read after the recovery: failed=%d err=%v", list.NamespacesFailed, err)
	}
	if got := firstEventList(t, fixture.kube, before); got != wantFirst {
		t.Fatalf("the read after the recovery started at %s, want %s", got, wantFirst)
	}
	if counts := eventsByNamespace(list); counts[namespaces[10]] != 3 {
		t.Fatalf("the recovered namespace returned %d events, want 3", counts[namespaces[10]])
	}
}

// A read that stops at a namespace, here because the caller gave up while
// that namespace was being listed, makes the next read start after it, so it
// is asked last and cannot hold back the others. From then on, reads over the
// item limit start at that same place every time.
func TestSystemReadsWarningEventsStartAfterAStoppedNamespaceAndThenStayThere(t *testing.T) {
	namespaces, events := manyEventNamespaces()
	stalled := "/api/v1/namespaces/" + namespaces[10] + "/events"
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fixture := newSystemReadsFixture(t, metricsOn(namespaces, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = events
		kube.onEventPage = func(_ http.ResponseWriter, request *http.Request, _ int) bool {
			if request.URL.Path != stalled {
				return false
			}
			cancel()
			<-request.Context().Done()
			return true
		}
	})
	stopped, err := fixture.reads.WarningEvents(ctx, "prod")
	if err != nil {
		t.Fatal(err)
	}
	if !stopped.Partial || stopped.Truncated {
		t.Fatalf("stopped read: partial=%v truncated=%v; want a partial read stopped at %s", stopped.Partial, stopped.Truncated, namespaces[10])
	}
	fixture.kube.mu.Lock()
	fixture.kube.onEventPage = nil
	fixture.kube.mu.Unlock()
	want := "/api/v1/namespaces/" + namespaces[11] + "/events"
	var second []string
	for read := range 2 {
		before := len(fixture.kube.eventListPaths())
		list, err := fixture.reads.WarningEvents(t.Context(), "prod")
		if err != nil {
			t.Fatalf("read %d after the stop: %v", read, err)
		}
		if got := firstEventList(t, fixture.kube, before); got != want {
			t.Fatalf("read %d after the stop started at %s, want %s", read, got, want)
		}
		if !list.Truncated || len(list.Events) != systemEventItems {
			t.Fatalf("read %d after the stop: %d events, truncated=%v; want the limit", read, len(list.Events), list.Truncated)
		}
		if read == 0 {
			second = eventKeys(list)
		} else if !slices.Equal(eventKeys(list), second) {
			t.Fatal("two reads over the limit after the stop returned other events, or another order")
		}
	}
}
