package fakeaws

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func route53Do(t *testing.T, server *Server, path string, query url.Values) (int, string) {
	t.Helper()
	recorder := httptest.NewRecorder()
	request := awsRequest{service: "route53", path: path, method: http.MethodGet, params: query, region: "us-east-1",
		account: accountByID("111122223333"), scenario: ScenarioLoad5k}
	operation := worldOperation(request)
	handler, ok := worldHandlers[operation]
	if !ok {
		t.Fatalf("no world handler for %s (%q)", path, operation)
	}
	handler(server, recorder, request, server.worldFor(request))
	return recorder.Code, recorder.Body.String()
}

func route53Reply(t *testing.T, server *Server, path string, query url.Values) string {
	t.Helper()
	code, body := route53Do(t, server, path, query)
	if code != http.StatusOK {
		t.Fatalf("%s %v answered %d: %.300s", path, query, code, body)
	}
	return body
}

// between is the text between open and close in body, or "".
func between(body, open, close string) string {
	at := strings.Index(body, open)
	if at < 0 {
		return ""
	}
	rest := body[at+len(open):]
	end := strings.Index(rest, close)
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func TestWorldHasNoHostedZoneUnlessAsked(t *testing.T) {
	t.Setenv(EnvHostedZones, "")
	body := route53Reply(t, &Server{}, "/2013-04-01/hostedzone", url.Values{})
	if strings.Contains(body, "<HostedZone>") || !strings.Contains(body, "<IsTruncated>false</IsTruncated>") {
		t.Fatalf("zones served with the switch unset: %s", body)
	}
}

func TestWorldHostedZonesPageByHundred(t *testing.T) {
	t.Setenv(EnvHostedZones, "150")
	server := &Server{}
	first := route53Reply(t, server, "/2013-04-01/hostedzone", url.Values{})
	if got := strings.Count(first, "<HostedZone>"); got != 100 || between(first, "<NextMarker>", "<") != worldZoneID(100) {
		t.Fatalf("first page: %d zones, body %.300s", got, first)
	}
	second := route53Reply(t, server, "/2013-04-01/hostedzone", url.Values{"marker": {worldZoneID(100)}})
	if got := strings.Count(second, "<HostedZone>"); got != 50 || !strings.Contains(second, "<IsTruncated>false</IsTruncated>") {
		t.Fatalf("second page: %d zones, body %.300s", got, second)
	}
}

// A marker the server never issued is refused as Route 53 refuses it, so a
// reader that sends one fails instead of restarting from the first page.
func TestWorldHostedZonesRefuseAnUnissuedMarker(t *testing.T) {
	t.Setenv(EnvHostedZones, "250")
	for _, marker := range []string{"ZLOADZONE000050", worldZoneID(0), worldZoneID(300), "ZOTHER", "ZLOADZONE100"} {
		code, body := route53Do(t, &Server{}, "/2013-04-01/hostedzone", url.Values{"marker": {marker}})
		if code != http.StatusBadRequest || !strings.Contains(body, "InvalidInput") {
			t.Fatalf("marker %q answered %d: %.300s", marker, code, body)
		}
	}
}

// Each page holds one CNAME to a load balancer, a record the reader keeps,
// so the records past a page cap are rows really missing.
func TestWorldZoneRecordsAnswerOneStoredRecordAPage(t *testing.T) {
	t.Setenv(EnvHostedZones, "1")
	t.Setenv(EnvZoneRecordPages, "3")
	server := &Server{}
	path := "/2013-04-01/hostedzone/" + worldZoneID(0) + "/rrset"
	query := url.Values{}
	var names []string
	for pages := 0; pages < 10; pages++ {
		body := route53Reply(t, server, path, query)
		if between(body, "<Type>", "<") != "CNAME" || between(body, "<Value>", "<") != WorldRecordTarget {
			t.Fatalf("page %d is not one CNAME to the load balancer: %.400s", pages, body)
		}
		names = append(names, between(body, "<Name>", "<"))
		if !strings.Contains(body, "<IsTruncated>true</IsTruncated>") {
			break
		}
		query = url.Values{"name": {between(body, "<NextRecordName>", "<")}, "type": {between(body, "<NextRecordType>", "<")}}
	}
	want := []string{worldRecordName(0, 0), worldRecordName(1, 0), worldRecordName(2, 0)}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("records %v, want %v", names, want)
	}
	if code, body := route53Do(t, server, "/2013-04-01/hostedzone/"+worldZoneID(1)+"/rrset", url.Values{}); code != http.StatusNotFound {
		t.Fatalf("a zone past the count answered %d: %.300s", code, body)
	}
}

func TestWorldZoneRecordsRefuseAnUnissuedStart(t *testing.T) {
	t.Setenv(EnvHostedZones, "2")
	t.Setenv(EnvZoneRecordPages, "3")
	path := "/2013-04-01/hostedzone/" + worldZoneID(0) + "/rrset"
	for _, start := range []url.Values{
		{"name": {worldRecordName(0, 0)}, "type": {"CNAME"}}, // page 0 is never a next page
		{"name": {worldRecordName(3, 0)}, "type": {"CNAME"}}, // past the last page
		{"name": {worldRecordName(1, 1)}, "type": {"CNAME"}}, // another zone's record
		{"name": {worldRecordName(1, 0)}, "type": {"A"}},     // a type never issued
		{"name": {"www.example.com."}, "type": {"CNAME"}},
	} {
		code, body := route53Do(t, &Server{}, path, start)
		if code != http.StatusBadRequest || !strings.Contains(body, "InvalidInput") {
			t.Fatalf("start %v answered %d: %.300s", start, code, body)
		}
	}
}
