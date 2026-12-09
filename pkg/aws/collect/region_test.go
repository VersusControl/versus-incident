package collect

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/smithy-go"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/optin"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/awsauth"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// noRegionalHost answers like a resolver for a service with no endpoint in
// the region: the pinned host does not exist. Other hosts go through.
type noRegionalHost struct {
	next   aws.HTTPClient
	prefix string
}

func (client noRegionalHost) Do(request *http.Request) (*http.Response, error) {
	if strings.HasPrefix(request.URL.Host, client.prefix+".") {
		return nil, &url.Error{Op: request.Method, URL: request.URL.String(), Err: &net.OpError{Op: "dial", Net: "tcp",
			Err: &net.DNSError{Err: "no such host", Name: request.URL.Host, IsNotFound: true}}}
	}
	return client.next.Do(request)
}

func TestErrorCodeNamesAServiceMissingInTheRegion(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&net.DNSError{Err: "no such host", Name: "servicecatalog-appregistry.ap-southeast-5.amazonaws.com", IsNotFound: true}, CodeNotInRegion},
		{&smithy.GenericAPIError{Code: "UnsupportedAPIEndpointException"}, CodeNotInRegion},
		{&smithy.GenericAPIError{Code: "UnsupportedOperation", Message: "The functionality you requested is not available in this region."}, CodeNotInRegion},
		// A resolver that cannot answer is the network, not a missing service.
		{&net.DNSError{Err: "server misbehaving", Name: "ec2.us-east-1.amazonaws.com", IsTemporary: true}, awsauth.ErrNetwork.Error()},
		{&smithy.GenericAPIError{Code: "UnsupportedOperation", Message: "instance type not supported"}, awsauth.ErrNetwork.Error()},
	}
	for _, c := range cases {
		if got := errorCode(c.err); got != c.want {
			t.Errorf("errorCode(%v) = %q, want %q", c.err, got, c.want)
		}
	}
	if transientCode(CodeNotInRegion) {
		t.Fatal("a service missing in a region is not a passing failure")
	}
}

// A service with no endpoint in a region (AppRegistry in a new region, say)
// is reported as not available there: the unit reads as done, not failed,
// with a gap naming why it holds nothing, so Settings does not show a
// failure for it. It is logged once, not on every run.
func TestServiceMissingInARegionIsNotAvailableNotAFailure(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	const region = "ap-southeast-5"
	var logged []string
	h.collector.logf = func(format string, args ...any) { logged = append(logged, format) }
	writer := h.store.Writer(productionAccount)
	for _, entry := range specs {
		if entry.service != snapshot.AppRegistryService {
			continue
		}
		unit := model.Unit{Account: productionAccount, Region: region, Service: entry.service}
		c := &call{env: env{account: productionAccount, region: region, credentials: testCredentials(productionAccount),
			httpClient: noRegionalHost{next: h.fake.HTTPClient(), prefix: regionalHosts["appregistry"]}, limiter: h.limiter, sleep: noSleep},
			unit: unit, partition: "aws", endpointRegion: region, now: time.Now(), writer: writer}
		report := h.collector.runUnit(context.Background(), c, entry)
		if report.ErrorCode != CodeNotInRegion || report.Outcome != OutcomeCommitted {
			t.Fatalf("report = %+v, want %q and committed", report, CodeNotInRegion)
		}
		statuses, err := h.store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Region: region, Service: entry.service})
		if err != nil || len(statuses) != 1 {
			t.Fatalf("unit status %+v %v", statuses, err)
		}
		sync := statuses[0].Sync
		if sync.State != model.SyncOK || len(sync.Gaps) != 1 || sync.Gaps[0].Reason != model.GapNotInRegion {
			t.Fatalf("unit sync = %+v, want ok with a not-available gap", sync)
		}
		// The next run finds the same: nothing new to say.
		again := *c
		if report := h.collector.runUnit(context.Background(), &again, entry); report.ErrorCode != CodeNotInRegion {
			t.Fatalf("second run = %+v, want %q", report, CodeNotInRegion)
		}
		missing := 0
		for _, line := range logged {
			if strings.Contains(line, "failed") {
				t.Fatalf("logged as a failure: %q", line)
			}
			if strings.Contains(line, "not available in region") {
				missing++
			}
		}
		if missing != 1 {
			t.Fatalf("not-available lines over two runs = %d, want 1: %q", missing, logged)
		}
		return
	}
	t.Fatal(errors.New("no AppRegistry collector"))
}

// A unit that already holds data from a region read there before, so its
// endpoint exists: a host that stops resolving (a DNS firewall, a private
// zone mistake) is a network failure, and the stored data keeps its age
// instead of looking freshly read.
func TestMissingHostForAUnitWithDataIsANetworkFailure(t *testing.T) {
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	const region = "ap-southeast-5"
	writer := h.store.Writer(productionAccount)
	for _, entry := range specs {
		if entry.service != snapshot.AppRegistryService {
			continue
		}
		unit := model.Unit{Account: productionAccount, Region: region, Service: entry.service}
		if _, err := writer.Commit(unit, snapshot.Candidate{Resources: []model.Resource{{
			ARN: "arn:aws:servicecatalog:ap-southeast-5:" + productionAccount + ":/applications/shop", Service: entry.service,
			Type: "application", Account: productionAccount, Region: region, Name: "shop"}}}); err != nil {
			t.Fatal(err)
		}
		c := &call{env: env{account: productionAccount, region: region, credentials: testCredentials(productionAccount),
			httpClient: noRegionalHost{next: h.fake.HTTPClient(), prefix: regionalHosts["appregistry"]}, limiter: h.limiter, sleep: noSleep},
			unit: unit, partition: "aws", endpointRegion: region, now: time.Now(), writer: writer}
		report := h.collector.runUnit(context.Background(), c, entry)
		if report.ErrorCode != awsauth.ErrNetwork.Error() || report.Outcome != OutcomeKept {
			t.Fatalf("report = %+v, want network and kept", report)
		}
		statuses, err := h.store.Sync(context.Background(), snapshot.Query{Account: productionAccount, Region: region, Service: entry.service})
		if err != nil || len(statuses) != 1 || statuses[0].Sync.State != model.SyncFailed {
			t.Fatalf("unit status %+v %v, want failed", statuses, err)
		}
		return
	}
	t.Fatal("no AppRegistry collector")
}

// The application comes from the first configured tag key that is both set
// and allowlisted: a key that is not allowlisted does not hide a later one
// that is.
func TestTagApplicationSkipsKeysThatAreNotAllowlisted(t *testing.T) {
	c := &call{appTagKeys: []string{"app", "service"}, allowlist: map[string]bool{"service": true}}
	var resource model.Resource
	c.applyTags(&resource, map[string]string{"app": "hidden", "service": "checkout"})
	if resource.App != "checkout" || resource.AppTag != "service" || resource.AppSource != snapshot.AppSourceTags {
		t.Fatalf("app = %q from %q (%q), want checkout from the allowlisted service tag", resource.App, resource.AppTag, resource.AppSource)
	}
	if resource.Tags["app"] != model.RedactedValue {
		t.Fatalf("the unlisted tag value was kept: %v", resource.Tags)
	}
}

// refuseOneCall answers one EC2 action in one Region the way EC2 refuses a
// token (AuthFailure), as AWS did for an enabled Region in a real account,
// or with code when set; every other request goes through.
type refuseOneCall struct {
	next   aws.HTTPClient
	host   string
	action string
	code   string
}

func (client refuseOneCall) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Host == client.host && request.Body != nil {
		body, err := io.ReadAll(request.Body)
		request.Body.Close()
		if err != nil {
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		if strings.Contains(string(body), "Action="+client.action+"&") {
			code, status := "AuthFailure", http.StatusUnauthorized
			if client.code != "" {
				code, status = client.code, http.StatusForbidden
			}
			refusal := `<?xml version="1.0" encoding="UTF-8"?><Response><Errors><Error><Code>` + code + `</Code>` +
				`<Message>AWS was not able to validate the provided access credentials</Message></Error></Errors>` +
				`<RequestID>refused-call</RequestID></Response>`
			return &http.Response{StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
				Header: http.Header{"Content-Type": []string{"text/xml;charset=UTF-8"}}, ContentLength: int64(len(refusal)),
				Body: io.NopCloser(strings.NewReader(refusal)), Request: request}, nil
		}
	}
	return client.next.Do(request)
}

// An enabled Region where one call answers AuthFailure while the account
// signs in and other reads there succeed is a read that failed for its
// credentials: a real gap with that cause, never a Region that is not
// enabled, and Coverage does not count it as one. The log line names the
// call and AWS's code, not AWS's message.
func TestRefusedCallInAnEnabledRegionIsAGapNotARegionOff(t *testing.T) {
	const refusedRegion = "eu-west-1"
	var (
		logMu sync.Mutex
		lines []string
	)
	logf := func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		lines = append(lines, fmt.Sprintf(format, args...))
	}
	h := newHarness(t, fakeaws.ScenarioBadDeploy,
		WithAccountHealth(func(string) AccountHealth { return AccountHealthHealthy }), WithLogger(logf))
	h.collector.httpClient = refuseOneCall{next: h.collector.httpClient, host: "ec2." + refusedRegion + ".amazonaws.com", action: "DescribeVpcs"}

	only := map[string]bool{}
	for _, unit := range []model.Unit{
		{Account: productionAccount, Region: testRegion, Service: "vpc"},
		{Account: productionAccount, Region: refusedRegion, Service: "vpc"},
		{Account: productionAccount, Region: refusedRegion, Service: "ec2"},
	} {
		only[unit.Key()] = true
	}
	report, err := h.collector.sync(context.Background(), target(productionAccount, testRegion, refusedRegion), nil, only)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Units) != len(only) {
		t.Fatalf("units = %+v", report.Units)
	}
	for _, unit := range report.Units {
		refused := unit.Unit.Region == refusedRegion && unit.Unit.Service == "vpc"
		switch {
		case refused && (unit.Outcome != OutcomeKept || unit.ErrorCode != CodeCredentialsRefused):
			t.Fatalf("refused vpc read = %s code %q, want kept with %q", unit.Outcome, unit.ErrorCode, CodeCredentialsRefused)
		case !refused && unit.Outcome != OutcomeCommitted:
			t.Fatalf("%s/%s = %s code %q, want committed", unit.Unit.Region, unit.Unit.Service, unit.Outcome, unit.ErrorCode)
		}
	}

	coverage, err := h.store.Coverage(context.Background(), snapshot.CoverageScope{Account: productionAccount})
	if err != nil {
		t.Fatal(err)
	}
	if coverage.NotGaps.RegionsNotEnabled != 0 {
		t.Fatalf("regions not enabled = %d, want 0", coverage.NotGaps.RegionsNotEnabled)
	}
	gap := false
	for _, row := range coverage.NotRead {
		if row.Source == "vpc" {
			gap = true
		}
	}
	if !gap {
		t.Fatalf("the refused vpc read is not a not-read row: %+v", coverage.NotRead)
	}

	logMu.Lock()
	defer logMu.Unlock()
	failed := 0
	for _, line := range lines {
		if strings.Contains(line, "region="+refusedRegion+" service=vpc failed") {
			failed++
			if !strings.Contains(line, "code="+CodeCredentialsRefused+" call=EC2.DescribeVpcs aws_code=AuthFailure") {
				t.Fatalf("failure line does not name the call and AWS's code: %q", line)
			}
		}
		if strings.Contains(line, "validate the provided access credentials") {
			t.Fatalf("AWS's message reached the log: %q", line)
		}
	}
	if failed != 1 {
		t.Fatalf("failure lines = %d, want 1: %q", failed, lines)
	}
}

// countRegionReads counts the DescribeRegions calls that reach AWS.
type countRegionReads struct {
	next  aws.HTTPClient
	mu    *sync.Mutex
	calls *int
}

func (client countRegionReads) Do(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		request.Body.Close()
		if err != nil {
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		if strings.Contains(string(body), "Action=DescribeRegions&") {
			client.mu.Lock()
			*client.calls++
			client.mu.Unlock()
		}
	}
	return client.next.Do(request)
}

// A Region is off only when the account's opt-in status lists it as not
// opted in, and that status is read once per account for hours, not once
// per unit or per run: every unit refused in the off Region reads as not
// enabled after one DescribeRegions call, a second sync inside the window
// reads it again from memory, and only an expired status is read again.
func TestRegionOffComesFromOneCachedOptInRead(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioRegionNotEnabled, clock,
		WithAccountHealth(func(string) AccountHealth { return AccountHealthHealthy }))
	var (
		mu    sync.Mutex
		calls int
	)
	h.collector.httpClient = countRegionReads{next: h.collector.httpClient, mu: &mu, calls: &calls}
	readCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
	tgt := target(productionAccount, testRegion, fakeaws.NotEnabledRegion)
	check := func(round string) {
		t.Helper()
		report := mustSync(t, h, tgt, KindInventory)
		off := 0
		for _, unit := range report.Units {
			switch {
			case unit.Unit.Region != fakeaws.NotEnabledRegion, unit.Outcome == OutcomeCommitted:
				// A read the fake answers in every Region proves nothing here.
			case unit.ErrorCode == awsauth.ErrRegionDisabled.Error():
				off++
			default:
				t.Fatalf("%s: %s/%s = %s code %q, want region_disabled", round, unit.Unit.Region, unit.Unit.Service, unit.Outcome, unit.ErrorCode)
			}
		}
		if off < 3 {
			t.Fatalf("%s: %d units read the off Region, want several", round, off)
		}
	}
	check("first sync")
	if got := readCount(); got != 1 {
		t.Fatalf("opt-in status read %d times on the first sync, want once", got)
	}
	clock.Advance(regionRecheckAfter)
	check("second sync")
	if got := readCount(); got != 1 {
		t.Fatalf("opt-in status read %d times after a second sync inside its window, want once", got)
	}
	clock.Advance(regionStatusTTL)
	check("sync after the status expired")
	if got := readCount(); got != 2 {
		t.Fatalf("opt-in status read %d times after it expired, want twice", got)
	}
}

// regionReads wires a harness for the opt-in tests: the DescribeRegions
// calls that reach AWS are counted, and the log is kept.
type regionReads struct {
	mu    sync.Mutex
	calls int
	lines []string
}

func (reads *regionReads) count() int {
	reads.mu.Lock()
	defer reads.mu.Unlock()
	return reads.calls
}

func (reads *regionReads) logf(format string, args ...any) {
	reads.mu.Lock()
	defer reads.mu.Unlock()
	reads.lines = append(reads.lines, fmt.Sprintf(format, args...))
}

// logged counts the log lines holding text.
func (reads *regionReads) logged(text string) int {
	reads.mu.Lock()
	defer reads.mu.Unlock()
	count := 0
	for _, line := range reads.lines {
		if strings.Contains(line, text) {
			count++
		}
	}
	return count
}

// counted counts the DescribeRegions calls sent through next.
func (reads *regionReads) counted(next aws.HTTPClient) aws.HTTPClient {
	return countRegionReads{next: next, mu: &reads.mu, calls: &reads.calls}
}

// syncOne runs one sync of a single unit and returns its report.
func syncOne(t *testing.T, ctx context.Context, h harness, unit model.Unit) (UnitReport, error) {
	t.Helper()
	report, err := h.collector.sync(ctx, target(unit.Account, testRegion, unit.Region), nil, map[string]bool{unit.Key(): true})
	for _, got := range report.Units {
		if got.Unit == unit {
			return got, err
		}
	}
	return UnitReport{}, err
}

// homeEC2 is the EC2 host the opt-in status is read from.
var homeEC2 = "ec2." + homeRegionOf("eu-west-1") + ".amazonaws.com"

// An opt-in status that can't be read (the reader may not call
// DescribeRegions) proves nothing: a refused call stays a gap with its
// credentials cause, never a Region that is off. The read is not tried
// again for regionRecheckAfter, then once; the failed read is logged once,
// naming the permission to check, and the unit's persistent failure is
// logged once, not on every run.
func TestUnreadableOptInStatusLeavesARefusalAGap(t *testing.T) {
	const refusedRegion = "eu-west-1"
	clock := &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	reads := &regionReads{}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock,
		WithAccountHealth(func(string) AccountHealth { return AccountHealthHealthy }), WithLogger(reads.logf))
	refused := refuseOneCall{next: h.collector.httpClient, host: "ec2." + refusedRegion + ".amazonaws.com", action: "DescribeVpcs"}
	h.collector.httpClient = reads.counted(refuseOneCall{next: refused, host: homeEC2, action: "DescribeRegions", code: "UnauthorizedOperation"})
	unit := model.Unit{Account: productionAccount, Region: refusedRegion, Service: "vpc"}

	check := func(round string, wantReads int) {
		t.Helper()
		report, err := syncOne(t, context.Background(), h, unit)
		if err != nil {
			t.Fatal(err)
		}
		if report.Outcome != OutcomeKept || report.ErrorCode != CodeCredentialsRefused {
			t.Fatalf("%s: unit = %s code %q, want kept with %q", round, report.Outcome, report.ErrorCode, CodeCredentialsRefused)
		}
		if got := reads.count(); got != wantReads {
			t.Fatalf("%s: opt-in status read %d times, want %d", round, got, wantReads)
		}
	}
	check("first run", 1)
	clock.Advance(regionRecheckAfter - time.Minute)
	check("run inside the recheck gap", 1)
	clock.Advance(time.Minute)
	check("run after the recheck gap", 2)

	if got := reads.logged("region opt-in status not read code=" + CodeDenied); got != 1 {
		t.Fatalf("opt-in failure lines = %d, want 1: %q", got, reads.lines)
	}
	if got := reads.logged("ec2:DescribeRegions"); got != 1 {
		t.Fatalf("the opt-in failure line does not name ec2:DescribeRegions: %q", reads.lines)
	}
	if got := reads.logged("region=" + refusedRegion + " service=vpc failed code=" + CodeCredentialsRefused); got != 1 {
		t.Fatalf("unit failure lines over three runs = %d, want 1: %q", got, reads.lines)
	}
}

// A refusal in a Region the cached status lists as enabled reads the
// status again once regionRecheckAfter has passed (the Region may have
// been turned off since), and not before.
func TestRefusalInAnEnabledRegionRereadsTheStatusAfterTheGap(t *testing.T) {
	const refusedRegion = "eu-west-1"
	clock := &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	reads := &regionReads{}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock,
		WithAccountHealth(func(string) AccountHealth { return AccountHealthHealthy }), WithLogger(reads.logf))
	h.collector.httpClient = reads.counted(refuseOneCall{next: h.collector.httpClient, host: "ec2." + refusedRegion + ".amazonaws.com", action: "DescribeVpcs"})
	unit := model.Unit{Account: productionAccount, Region: refusedRegion, Service: "vpc"}
	for _, step := range []struct {
		advance time.Duration
		reads   int
	}{{0, 1}, {regionRecheckAfter - time.Minute, 1}, {time.Minute, 2}, {regionRecheckAfter - time.Minute, 2}, {time.Minute, 3}} {
		clock.Advance(step.advance)
		report, err := syncOne(t, context.Background(), h, unit)
		if err != nil {
			t.Fatal(err)
		}
		if report.ErrorCode != CodeCredentialsRefused {
			t.Fatalf("after %s: code %q, want %q", step.advance, report.ErrorCode, CodeCredentialsRefused)
		}
		if got := reads.count(); got != step.reads {
			t.Fatalf("after %s: opt-in status read %d times, want %d", step.advance, got, step.reads)
		}
	}
	if got := reads.logged("region opt-in status not read"); got != 0 {
		t.Fatalf("a status that reads logged a failure: %q", reads.lines)
	}
}

// Once the status has listed a Region as not opted in, a read that fails
// after the status expired keeps that answer: the Region's units stay off,
// not gaps, and the failed read is logged once.
func TestFailedRereadKeepsTheLastNotOptedInAnswer(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	reads := &regionReads{}
	h := harnessAt(t, fakeaws.ScenarioRegionNotEnabled, clock,
		WithAccountHealth(func(string) AccountHealth { return AccountHealthHealthy }), WithLogger(reads.logf))
	answering := h.collector.httpClient
	h.collector.httpClient = reads.counted(answering)
	unit := model.Unit{Account: productionAccount, Region: fakeaws.NotEnabledRegion, Service: "vpc"}
	report, err := syncOne(t, context.Background(), h, unit)
	if err != nil || report.ErrorCode != awsauth.ErrRegionDisabled.Error() {
		t.Fatalf("first run: code %q (%v), want region_disabled", report.ErrorCode, err)
	}

	h.collector.httpClient = reads.counted(refuseOneCall{next: answering, host: homeEC2, action: "DescribeRegions", code: "UnauthorizedOperation"})
	clock.Advance(regionStatusTTL)
	report, err = syncOne(t, context.Background(), h, unit)
	if err != nil || report.ErrorCode != awsauth.ErrRegionDisabled.Error() {
		t.Fatalf("run after the status expired and its read failed: code %q (%v), want region_disabled", report.ErrorCode, err)
	}
	if got := reads.count(); got != 2 {
		t.Fatalf("opt-in status read %d times, want 2", got)
	}
	if got := reads.logged("region opt-in status not read"); got != 1 {
		t.Fatalf("opt-in failure lines = %d, want 1: %q", got, reads.lines)
	}
}

// cancelOnRegionRead ends the sync the moment the opt-in status is read,
// as a shutdown would.
type cancelOnRegionRead struct {
	next   aws.HTTPClient
	cancel context.CancelFunc
}

func (client cancelOnRegionRead) Do(request *http.Request) (*http.Response, error) {
	if request.URL.Host == homeEC2 && request.Body != nil {
		body, err := io.ReadAll(request.Body)
		request.Body.Close()
		if err != nil {
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		if strings.Contains(string(body), "Action=DescribeRegions&") {
			client.cancel()
			<-request.Context().Done()
			return nil, &url.Error{Op: request.Method, URL: request.URL.String(), Err: request.Context().Err()}
		}
	}
	return client.next.Do(request)
}

// A read of the opt-in status cut short because the sync stopped is not an
// attempt: the next sync, at the same moment, reads the status and finds
// the Region off, instead of waiting out the recheck gap and leaving its
// refusals as gaps. The stopped read logs nothing.
func TestCancelledOptInReadIsNotAnAttempt(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	reads := &regionReads{}
	h := harnessAt(t, fakeaws.ScenarioRegionNotEnabled, clock,
		WithAccountHealth(func(string) AccountHealth { return AccountHealthHealthy }), WithLogger(reads.logf))
	answering := h.collector.httpClient
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.collector.httpClient = reads.counted(cancelOnRegionRead{next: answering, cancel: cancel})
	unit := model.Unit{Account: productionAccount, Region: fakeaws.NotEnabledRegion, Service: "vpc"}
	_, _ = syncOne(t, ctx, h, unit)
	if got := reads.count(); got != 1 {
		t.Fatalf("the stopped sync read the opt-in status %d times, want 1", got)
	}

	h.collector.httpClient = reads.counted(answering)
	report, err := syncOne(t, context.Background(), h, unit)
	if err != nil || report.ErrorCode != awsauth.ErrRegionDisabled.Error() {
		t.Fatalf("next sync: code %q (%v), want region_disabled", report.ErrorCode, err)
	}
	if got := reads.count(); got != 2 {
		t.Fatalf("opt-in status read %d times, want the next sync to read it again", got)
	}
	if got := reads.logged("region opt-in status not read"); got != 0 {
		t.Fatalf("the stopped read was logged: %q", reads.lines)
	}
}

// The one DescribeRegions read that decides a refusal is a Region that is
// off is counted in the call ledger under ec2 in the Region it is signed
// in, not against the unit whose refusal asked for it: the off Region's
// row holds only the unit's own refused call.
func TestOptInReadIsLedgeredUnderEC2InItsSigningRegion(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	ledger := newLedgerRecorder()
	reads := &regionReads{}
	h := harnessAt(t, fakeaws.ScenarioRegionNotEnabled, clock,
		WithAccountHealth(func(string) AccountHealth { return AccountHealthHealthy }), WithCallLedger(ledger.record))
	h.collector.httpClient = reads.counted(h.collector.httpClient)
	unit := model.Unit{Account: productionAccount, Region: fakeaws.NotEnabledRegion, Service: "vpc"}
	report, err := syncOne(t, context.Background(), h, unit)
	if err != nil || report.ErrorCode != awsauth.ErrRegionDisabled.Error() {
		t.Fatalf("unit: code %q (%v), want region_disabled", report.ErrorCode, err)
	}
	if got := reads.count(); got != 1 {
		t.Fatalf("opt-in status read %d times, want 1", got)
	}
	home := homeRegionOf(fakeaws.NotEnabledRegion)
	var optInRow, unitRow storage.AWSCallCount
	for _, row := range ledger.rows(t) {
		switch {
		case row.Region == home && row.Source == optInLedgerSource:
			optInRow = row
		case row.Region == unit.Region && row.Source == unit.Service:
			unitRow = row
		}
	}
	if optInRow.Calls != 1 || optInRow.AccountID != productionAccount || optInRow.Runs != 0 {
		t.Fatalf("opt-in read row = %+v, want one call under ec2 in %s and no run", optInRow, home)
	}
	if unitRow.Calls != int64(report.Calls) || unitRow.Calls != 1 {
		t.Fatalf("off Region's row = %+v (unit made %d calls), want only the refused call", unitRow, report.Calls)
	}
	if total := ledger.total(t); total != 2 {
		t.Fatalf("ledger counted %d calls, want 2", total)
	}
}

// A status the settings health check already read is the collector's
// answer too: a refusal in a Region that status lists as not opted in
// reads as off without a second DescribeRegions call.
func TestSharedOptInStatusServesTheCollectorWithoutAnotherRead(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)}
	resolver := optin.NewResolver()
	if _, _, err := resolver.Read(context.Background(), productionAccount, clock.Now(), 0, func(context.Context) ([]optin.Region, error) {
		return []optin.Region{{Name: testRegion, Status: "opt-in-not-required"}, {Name: fakeaws.NotEnabledRegion, Status: optin.NotOptedIn}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	reads := &regionReads{}
	h := harnessAt(t, fakeaws.ScenarioRegionNotEnabled, clock,
		WithAccountHealth(func(string) AccountHealth { return AccountHealthHealthy }), WithRegionStatus(resolver))
	h.collector.httpClient = reads.counted(h.collector.httpClient)
	clock.Advance(time.Minute)
	unit := model.Unit{Account: productionAccount, Region: fakeaws.NotEnabledRegion, Service: "vpc"}
	report, err := syncOne(t, context.Background(), h, unit)
	if err != nil || report.ErrorCode != awsauth.ErrRegionDisabled.Error() {
		t.Fatalf("unit: code %q (%v), want region_disabled", report.ErrorCode, err)
	}
	if got := reads.count(); got != 0 {
		t.Fatalf("the collector read the opt-in status %d times beside the shared read, want 0", got)
	}
}
