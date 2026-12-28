package kubernetes

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"unsafe"
)

// warningMessages builds count distinct Warning event messages.
func warningMessages(count int) []string {
	messages := make([]string, count)
	for index := range messages {
		messages[index] = fmt.Sprintf("probe failed %d", index)
	}
	return messages
}

// eventRequests counts the event list requests the fake API server answered.
func (kube *systemReadsKube) eventRequests() int {
	count := 0
	for _, request := range kube.seen() {
		if strings.HasSuffix(request.URL.Path, "/events") {
			count++
		}
	}
	return count
}

// The background Warning event read is not held to the list size of a screen:
// it returns every event when the cluster has a few thousand.
func TestSystemReadsWarningEventsReturnEveryEventOfAFewThousand(t *testing.T) {
	const total = systemEventItems - 500
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{"shop": warningMessages(total)}
	})
	events, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	if len(events.Events) != total || events.Truncated || events.Partial {
		t.Fatalf("events = %d, truncated=%v, partial=%v; want all %d and a complete list", len(events.Events), events.Truncated, events.Partial, total)
	}
	seen := map[string]bool{}
	for _, event := range events.Events {
		seen[event.Message] = true
	}
	if len(seen) != total {
		t.Fatalf("distinct events = %d, want %d: a page was read twice or skipped", len(seen), total)
	}
	counter := fixture.counter(t, systemReadWarningEvents)
	if counter.CutShort != 0 {
		t.Fatalf("counters = %+v, want no list counted as cut short", counter)
	}
	t.Logf("%d events: %d event requests, %d response bytes, %d bytes an event", total, fixture.kube.eventRequests(), counter.Bytes, counter.Bytes/total)
}

// With more Warning events than its item limit, the read returns the limit
// and says the list was cut.
func TestSystemReadsWarningEventsStopAtTheirItemLimitAndSayTruncated(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{"shop": warningMessages(systemEventItems + 2000)}
	})
	events, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	if len(events.Events) != systemEventItems || !events.Truncated {
		t.Fatalf("events = %d, truncated=%v; want %d and truncated", len(events.Events), events.Truncated, systemEventItems)
	}
	counter := fixture.counter(t, systemReadWarningEvents)
	if counter.CutShort != 1 {
		t.Fatalf("counters = %+v, want the cut list counted once", counter)
	}
	t.Logf("%d events: %d event requests, %d response bytes, %d bytes an event", systemEventItems, fixture.kube.eventRequests(), counter.Bytes, counter.Bytes/systemEventItems)
}

// eventsByNamespace counts the events a read returned for each namespace.
func eventsByNamespace(events WarningEventList) map[string]int {
	counts := map[string]int{}
	for _, event := range events.Events {
		counts[event.Namespace]++
	}
	return counts
}

// eventListPaths names, in order, the event lists the fake API server was
// asked for: one entry a list, however many pages it took.
func (kube *systemReadsKube) eventListPaths() []string {
	paths := []string{}
	for _, request := range kube.seen() {
		path := request.URL.Path
		if !strings.HasSuffix(path, "/events") || len(paths) > 0 && paths[len(paths)-1] == path {
			continue
		}
		paths = append(paths, path)
	}
	return paths
}

// The item limit is the total for one read. Listed namespace by namespace,
// the lists together return the limit, not the limit for each namespace.
func TestSystemReadsWarningEventsPerNamespaceListsShareOneItemLimit(t *testing.T) {
	const each = systemEventItems/2 - 100
	fixture := newSystemReadsFixture(t, metricsOn([]string{"alpha", "beta", "gamma"}, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{"alpha": warningMessages(each), "beta": warningMessages(each), "gamma": warningMessages(each)}
	})
	events, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	if len(events.Events) != systemEventItems || !events.Truncated || !events.PerNamespace {
		t.Fatalf("events = %d, truncated=%v, per_namespace=%v; want exactly %d over the namespace lists, and truncated", len(events.Events), events.Truncated, events.PerNamespace, systemEventItems)
	}
	counts := eventsByNamespace(events)
	if counts["alpha"] != each || counts["beta"] != each || counts["gamma"] != systemEventItems-2*each {
		t.Fatalf("events by namespace = %v; want two whole namespaces and the rest of the limit from the third", counts)
	}
	if counter := fixture.counter(t, systemReadWarningEvents); counter.CutShort != 1 {
		t.Fatalf("counters = %+v, want the cut list counted once", counter)
	}
	// 1,150 events are six pages of 200; the last list stops at 200 events.
	if requests := fixture.kube.eventRequests(); requests != 13 {
		t.Fatalf("event requests = %d, want 13: no page is asked for past the limit", requests)
	}
}

// eventKeys names the events of a read, in the order it returned them.
func eventKeys(events WarningEventList) []string {
	keys := make([]string, len(events.Events))
	for index, event := range events.Events {
		keys[index] = event.Namespace + "/" + event.Name + "/" + event.Message
	}
	return keys
}

// On a cluster with more events than the item limit, every read returns the
// same events in the same order, so the caller sees each of them again and
// can count how it recurs. The namespaces past the limit are not read.
func TestSystemReadsWarningEventsOverTheItemLimitReturnTheSameEventsEveryRead(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn([]string{"alpha", "beta", "delta", "gamma"}, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{
			"alpha": warningMessages(systemEventItems - 500),
			"beta":  warningMessages(1000),
			"delta": warningMessages(7),
			"gamma": warningMessages(9),
		}
	})
	const wantLists = "/api/v1/namespaces/alpha/events /api/v1/namespaces/beta/events"
	var first []string
	for read := range 3 {
		listsBefore := len(fixture.kube.eventListPaths())
		events, err := fixture.reads.WarningEvents(t.Context(), "prod")
		if err != nil {
			t.Fatal(err)
		}
		counts := eventsByNamespace(events)
		if len(events.Events) != systemEventItems || !events.Truncated || counts["alpha"] != systemEventItems-500 || counts["beta"] != 500 {
			t.Fatalf("read %d: %d events %v, truncated=%v; want %d, cut inside beta", read, len(events.Events), counts, events.Truncated, systemEventItems)
		}
		if events.NamespacesSkipped != 2 {
			t.Fatalf("read %d skipped %d namespaces, want the two past the limit", read, events.NamespacesSkipped)
		}
		if lists := strings.Join(fixture.kube.eventListPaths()[listsBefore:], " "); lists != wantLists {
			t.Fatalf("read %d listed %s, want %s", read, lists, wantLists)
		}
		keys := eventKeys(events)
		if read == 0 {
			first = keys
			continue
		}
		if !slices.Equal(keys, first) {
			t.Fatalf("read %d returned other events, or another order, than the first read", read)
		}
	}
}

// The same holds when the limit is reached inside the last namespace of a
// call that could not take every namespace: the next read starts at the same
// namespace, not at the ones the call left for later.
func TestSystemReadsWarningEventsOverTheItemLimitDoNotRotateNamespaces(t *testing.T) {
	namespaces := make([]string, systemReadNamespacesPerCall+10)
	events := map[string][]string{}
	for index := range namespaces {
		namespaces[index] = fmt.Sprintf("team-%03d", index)
		events[namespaces[index]] = warningMessages(3)
	}
	last := namespaces[systemReadNamespacesPerCall-1]
	events[last] = warningMessages(systemEventItems)
	fixture := newSystemReadsFixture(t, metricsOn(namespaces, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = events
	})
	first, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Events) != systemEventItems || !first.Truncated || first.NamespacesSkipped != 10 {
		t.Fatalf("first read: %d events, truncated=%v, skipped=%d; want %d, cut inside %s, 10 namespaces left", len(first.Events), first.Truncated, first.NamespacesSkipped, systemEventItems, last)
	}
	second, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(eventKeys(second), eventKeys(first)) {
		t.Fatalf("second read returned other events, or another order, than the first: by namespace %v", eventsByNamespace(second))
	}
}

// The byte budget is the total for one read, as the item limit is: the
// namespace lists share it. Twelve namespaces of one 3 MiB page each hold
// more than the budget, so the read stops at the first page that no longer
// fits, says it was cut, and does not count that namespace as failed. The
// next read starts at the same namespace and returns the same events.
func TestSystemReadsWarningEventsPerNamespaceListsShareOneByteBudget(t *testing.T) {
	const namespaceCount, each, padding = 12, 200, 16 << 10
	namespaces := make([]string, namespaceCount)
	events := map[string][]string{}
	for index := range namespaces {
		namespaces[index] = fmt.Sprintf("team-%02d", index)
		events[namespaces[index]] = warningMessages(each)
	}
	fixture := newSystemReadsFixture(t, metricsOn(namespaces, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = events
		kube.eventPadding = padding
	})
	first, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	read := len(first.Events) / each
	if read == 0 || read >= namespaceCount || len(first.Events) != read*each {
		t.Fatalf("events = %d; want whole namespaces of %d, fewer than all %d: the lists share one byte budget", len(first.Events), each, namespaceCount)
	}
	if !first.Truncated || first.Partial || first.NamespacesFailed != 0 || first.NamespacesSkipped != namespaceCount-read {
		t.Fatalf("truncated=%v partial=%v failed=%d skipped=%d; want a cut read with no failed namespace and %d left", first.Truncated, first.Partial, first.NamespacesFailed, first.NamespacesSkipped, namespaceCount-read)
	}
	counter := fixture.counter(t, systemReadWarningEvents)
	if counter.Bytes > systemEventBytes || counter.Bytes < systemEventBytes/2 {
		t.Fatalf("bytes = %d, want the read held to one budget of %d", counter.Bytes, systemEventBytes)
	}
	if counter.CutShort != 1 || len(counter.Causes) != 0 {
		t.Fatalf("counters = %+v, want one cut and no failure", counter)
	}
	// The namespaces read and the one whose first page did not fit.
	if lists := len(fixture.kube.eventListPaths()); lists != read+1 {
		t.Fatalf("lists = %d, want %d", lists, read+1)
	}
	second, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(eventKeys(second), eventKeys(first)) {
		t.Fatalf("second read returned other events than the first: by namespace %v", eventsByNamespace(second))
	}
}

// An event's message has no length limit of its own. Messages of more than a
// megabyte are cut, and the returned list keeps only the cut text alive, not
// the decoded response it was cut from.
func TestSystemReadsWarningEventsRetainOnlyTheBoundedTextOfHugeMessages(t *testing.T) {
	const total = 20
	huge := strings.Repeat("M", 1250<<10)
	messages := make([]string, total)
	for index := range messages {
		messages[index] = huge
	}
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{"shop": messages}
		// Three such events fill one response body.
		kube.eventPageCap = 3
	})
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	events, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if err != nil {
		t.Fatal(err)
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	retained := int64(after.HeapAlloc) - int64(before.HeapAlloc)
	if len(events.Events) < 6 {
		t.Fatalf("events = %d, want at least two pages of huge messages read", len(events.Events))
	}
	kept := 0
	for _, event := range events.Events {
		if len(event.Message) > maxStringBytes {
			t.Fatalf("message of %d bytes returned", len(event.Message))
		}
		kept += len(event.Message) + len(event.Reason)
	}
	// Without the copy each event keeps its whole 1.25 MiB message alive.
	if limit := int64(4 << 20); retained > limit {
		t.Fatalf("the returned list keeps %d KiB alive for %d KiB of text; want under %d KiB", retained>>10, kept>>10, limit>>10)
	}
	runtime.KeepAlive(events)
}

// A cut value is a copy, so it does not keep the whole input alive.
func TestBoundStringCopiesACutValue(t *testing.T) {
	long := strings.Repeat("x", maxStringBytes*4)
	cut := boundString(long)
	if len(cut) != maxStringBytes {
		t.Fatalf("cut to %d bytes, want %d", len(cut), maxStringBytes)
	}
	if sharesMemory(cut, long) {
		t.Fatal("boundString returned a substring of its input")
	}
	short := strings.Repeat("y", 64)
	if got := boundString(short); got != short {
		t.Fatalf("a short value changed: %q", got)
	}
	message := scrubbedBounded(long, nil, 256)
	if len(message) != 256 || sharesMemory(message, long) {
		t.Fatalf("scrubbedBounded returned %d bytes sharing its input's memory", len(message))
	}
}

// sharesMemory reports whether part points into whole's bytes.
func sharesMemory(part, whole string) bool {
	if part == "" || whole == "" {
		return false
	}
	start := uintptr(unsafe.Pointer(unsafe.StringData(whole)))
	at := uintptr(unsafe.Pointer(unsafe.StringData(part)))
	return at >= start && at < start+uintptr(len(whole))
}

// A resource description is a list for a screen or an agent tool: its events
// still stop at the projection limit, however many the cluster holds.
func TestDescribeEventsStopAtTheProjectionLimit(t *testing.T) {
	const total = 3 * maxProjectionItems
	var eventRequests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/api":
			writeJSON(writer, map[string]any{"versions": []string{"v1"}})
		case "/apis":
			writeJSON(writer, map[string]any{"groups": []any{}})
		case "/api/v1":
			writeJSON(writer, map[string]any{"resources": []any{
				map[string]any{"name": "configmaps", "kind": "ConfigMap", "namespaced": true, "verbs": []string{"get", "list"}},
				map[string]any{"name": "events", "kind": "Event", "namespaced": true, "verbs": []string{"get", "list"}},
			}})
		case "/api/v1/namespaces/shop/configmaps/settings":
			writeJSON(writer, map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": map[string]any{"namespace": "shop", "name": "settings", "uid": "00000000-0000-4000-8000-000000000001"}})
		case "/api/v1/namespaces/shop/events":
			eventRequests.Add(1)
			query := request.URL.Query()
			offset, _ := strconv.Atoi(query.Get("continue"))
			limit, _ := strconv.Atoi(query.Get("limit"))
			end, metadata := total, map[string]any{}
			if limit > 0 && offset+limit < total {
				end = offset + limit
				metadata["continue"] = strconv.Itoa(end)
			}
			items := []any{}
			for position := offset; position < end; position++ {
				items = append(items, map[string]any{"kind": "Event", "type": "Warning", "metadata": map[string]any{"namespace": "shop", "name": fmt.Sprintf("event-%d", position)}})
			}
			writeJSON(writer, map[string]any{"metadata": metadata, "items": items})
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()
	service := newTestService(t, server.URL, Scope{ClusterID: "cluster-a"})
	description, err := service.Describe(t.Context(), "core~v1~configmaps", "shop", "settings")
	if err != nil {
		t.Fatal(err)
	}
	if len(description.Events) != maxProjectionItems || !description.Truncated || !containsString(description.Omitted, "events") {
		t.Fatalf("events = %d, truncated=%v, omitted=%v; want %d and the events marked cut", len(description.Events), description.Truncated, description.Omitted, maxProjectionItems)
	}
	if eventRequests.Load() != 1 {
		t.Fatalf("event requests = %d, want the one page a description reads", eventRequests.Load())
	}
}

// hangEventPagesFrom holds every event page that starts at or after offset
// until the request gives up, the way a stalled API server does.
func hangEventPagesFrom(offset int) func(http.ResponseWriter, *http.Request, int) bool {
	return func(_ http.ResponseWriter, request *http.Request, at int) bool {
		if at < offset {
			return false
		}
		<-request.Context().Done()
		return true
	}
}

// requireCutEventList checks a read that its budget ended partway: the events
// of the pages read are returned, marked as cut, with no error.
func requireCutEventList(t *testing.T, fixture *systemReadsFixture, events WarningEventList, err error, want int) {
	t.Helper()
	if err != nil {
		t.Fatalf("err = %v; want the events read before the budget ended", err)
	}
	if len(events.Events) != want || !events.Truncated {
		t.Fatalf("events = %d, truncated=%v; want %d and truncated", len(events.Events), events.Truncated, want)
	}
	counter := fixture.counter(t, systemReadWarningEvents)
	if counter.CutShort != 1 || counter.LastCause != "" || counter.LastListAt.IsZero() {
		t.Fatalf("counters = %+v, want one cut list and a read that succeeded", counter)
	}
}

// When the list's time ends after three pages, the read returns those three
// pages' events, marked as cut.
func TestSystemReadsWarningEventsKeepThePagesReadWhenTheirTimeEnds(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{"shop": warningMessages(3000)}
		kube.onEventPage = hangEventPagesFrom(600)
	})
	events, err := fixture.reads.WarningEvents(t.Context(), "prod")
	requireCutEventList(t, fixture, events, err, 600)
	if requests := fixture.kube.eventRequests(); requests != 4 {
		t.Fatalf("event requests = %d, want three pages and the one that timed out", requests)
	}
}

// When events too large for the byte budget end the list, the read returns
// the pages that fitted, marked as cut.
func TestSystemReadsWarningEventsKeepThePagesReadWhenTheByteBudgetEnds(t *testing.T) {
	const total, padding, page = 3000, 16 << 10, 200
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{"shop": warningMessages(total)}
		kube.eventPadding = padding
	})
	events, err := fixture.reads.WarningEvents(t.Context(), "prod")
	// Every page is under the budget on its own; the pages added up end it.
	fitted := int(defaultOperationBytes / (page * (padding + 512)))
	requireCutEventList(t, fixture, events, err, fitted*page)
	if counter := fixture.counter(t, systemReadWarningEvents); counter.Bytes != defaultOperationBytes {
		t.Fatalf("bytes = %d, want the whole byte budget spent", counter.Bytes)
	}
	if requests := fixture.kube.eventRequests(); requests != fitted+1 {
		t.Fatalf("event requests = %d, want %d: no page is asked for after the budget ends", requests, fitted+1)
	}
}

// When a server that answers short pages uses up the request budget, the read
// returns the pages it got, marked as cut.
func TestSystemReadsWarningEventsKeepThePagesReadWhenTheRequestBudgetEnds(t *testing.T) {
	const pageCap = 10
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{"shop": warningMessages(3000)}
		kube.eventPageCap = pageCap
	})
	events, err := fixture.reads.WarningEvents(t.Context(), "prod")
	requireCutEventList(t, fixture, events, err, systemEventRequests*pageCap)
	if requests := fixture.kube.eventRequests(); requests != systemEventRequests {
		t.Fatalf("event requests = %d, want the %d the budget allows", requests, systemEventRequests)
	}
}

// A list that fails before its first page is read is still an error.
func TestSystemReadsWarningEventsFailWhenTheFirstPageTimesOut(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{"shop": warningMessages(3000)}
		kube.onEventPage = hangEventPagesFrom(0)
	})
	events, err := fixture.reads.WarningEvents(t.Context(), "prod")
	var stopped *SystemReadError
	if !errors.As(err, &stopped) || stopped.Class != SystemReadTimeout || len(events.Events) != 0 {
		t.Fatalf("events = %d, err = %v; want a timeout and no events", len(events.Events), err)
	}
	if counter := fixture.counter(t, systemReadWarningEvents); counter.Causes[SystemReadTimeout] != 1 || !counter.LastListAt.IsZero() {
		t.Fatalf("counters = %+v, want one timeout and no list counted", counter)
	}
}

// Losing permission partway through the list is still an error: the pages
// read before it are not returned.
func TestSystemReadsWarningEventsFailWhenAPageIsForbidden(t *testing.T) {
	fixture := newSystemReadsFixture(t, metricsOn(nil, nil), func(kube *systemReadsKube, _ *Service) {
		kube.events = map[string][]string{"shop": warningMessages(3000)}
		kube.onEventPage = func(writer http.ResponseWriter, _ *http.Request, offset int) bool {
			if offset < 400 {
				return false
			}
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(writer, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden","code":403,"message":"events is forbidden"}`)
			return true
		}
	})
	events, err := fixture.reads.WarningEvents(t.Context(), "prod")
	if !errors.Is(err, ErrForbidden) || len(events.Events) != 0 {
		t.Fatalf("events = %d, err = %v; want forbidden and no events", len(events.Events), err)
	}
	if requests := fixture.kube.eventRequests(); requests != 3 {
		t.Fatalf("event requests = %d, want the two pages read and the refused one", requests)
	}
	if counter := fixture.counter(t, systemReadWarningEvents); counter.Causes[SystemReadForbidden] != 1 || counter.CutShort != 0 {
		t.Fatalf("counters = %+v, want one forbidden read and no cut list", counter)
	}
}
