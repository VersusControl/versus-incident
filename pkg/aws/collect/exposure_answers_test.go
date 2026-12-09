package collect

import (
	"context"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// apiShapes answers API Gateway as an account with every authorization
// form answers it, and records the share-filter parameters of the EC2
// snapshot and image calls. Every other call goes to the fake.
type apiShapes struct {
	next http.RoundTripper
	mu   sync.Mutex
	// privateRead counts reads of the private API's methods.
	privateRead int
	// filters are the EC2 share calls' filter parameters, by action.
	filters map[string][]string
}

func jsonAnswer(request *http.Request, body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Request: request,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func (shapes *apiShapes) RoundTrip(request *http.Request) (*http.Response, error) {
	if strings.HasPrefix(request.URL.Host, "ec2.") && request.Body != nil {
		raw, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		form := string(raw)
		for _, action := range []string{"DescribeSnapshots", "DescribeImages"} {
			if strings.Contains(form, "Action="+action+"&") {
				shapes.mu.Lock()
				if shapes.filters == nil {
					shapes.filters = map[string][]string{}
				}
				shapes.filters[action] = append(shapes.filters[action], form)
				shapes.mu.Unlock()
			}
		}
		request.Body = io.NopCloser(strings.NewReader(form))
		request.ContentLength = int64(len(form))
	}
	if !strings.HasPrefix(request.URL.Host, "apigateway.") {
		return shapes.next.RoundTrip(request)
	}
	switch path := request.URL.Path; path {
	case "/restapis":
		return jsonAnswer(request, `{"item":[{"id":"mixed","name":"mixed"},{"id":"priv","name":"priv","endpointConfiguration":{"types":["PRIVATE"]}},`+
			`{"id":"regional","name":"regional","endpointConfiguration":{"types":["REGIONAL"]}}]}`), nil
	case "/restapis/mixed/resources":
		// GET /orders is the one open method: the others use IAM, a
		// Lambda or Cognito authorizer or an API key, and OPTIONS is the
		// CORS preflight.
		return jsonAnswer(request, `{"item":[`+
			`{"id":"r1","path":"/orders","resourceMethods":{"GET":{"httpMethod":"GET","authorizationType":"NONE"},`+
			`"POST":{"httpMethod":"POST","authorizationType":"AWS_IAM"},"DELETE":{"httpMethod":"DELETE","authorizationType":"CUSTOM","authorizerId":"a1"},`+
			`"OPTIONS":{"httpMethod":"OPTIONS","authorizationType":"NONE"}}},`+
			`{"id":"r2","path":"/health","resourceMethods":{"GET":{"httpMethod":"GET","authorizationType":"NONE","apiKeyRequired":true}}},`+
			`{"id":"r3","path":"/items/{id}","resourceMethods":{"PATCH":{"httpMethod":"PATCH","authorizationType":"COGNITO_USER_POOLS"}}}]}`), nil
	case "/restapis/regional/resources":
		return jsonAnswer(request, `{"item":[{"id":"r4","path":"/","resourceMethods":{"GET":{"httpMethod":"GET","authorizationType":"AWS_IAM"}}}]}`), nil
	case "/restapis/priv/resources":
		shapes.mu.Lock()
		shapes.privateRead++
		shapes.mu.Unlock()
		return jsonAnswer(request, `{"item":[{"id":"r5","path":"/","resourceMethods":{"GET":{"httpMethod":"GET","authorizationType":"NONE"}}}]}`), nil
	case "/v2/apis":
		return jsonAnswer(request, `{"items":[{"apiId":"http1","name":"http1","protocolType":"HTTP"},{"apiId":"ws1","name":"ws1","protocolType":"WEBSOCKET"}]}`), nil
	case "/v2/apis/http1/routes":
		// A JWT authorizer, IAM, and one open webhook.
		return jsonAnswer(request, `{"items":[{"routeKey":"GET /me","authorizationType":"JWT","authorizerId":"j1"},`+
			`{"routeKey":"POST /hook","authorizationType":"NONE"},{"routeKey":"$default","authorizationType":"AWS_IAM"}]}`), nil
	case "/v2/apis/ws1/routes":
		return jsonAnswer(request, `{"items":[{"routeKey":"$connect","authorizationType":"NONE"},{"routeKey":"sendmessage","authorizationType":"NONE"}]}`), nil
	}
	return shapes.next.RoundTrip(request)
}

func shapedHarness(t *testing.T) (harness, *apiShapes, *fakeClock) {
	t.Helper()
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	shapes := &apiShapes{next: fake.HTTPClient().Transport}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock, WithHTTPClient(&http.Client{Transport: shapes}))
	h.fake = fake
	fake.SetClock(clock.Now)
	return h, shapes, clock
}

func syncUnit(t *testing.T, h harness, service string) {
	t.Helper()
	only := map[string]bool{model.Unit{Account: productionAccount, Region: testRegion, Service: service}.Key(): true}
	if _, err := h.collector.sync(context.Background(), target(productionAccount), []Kind{KindInventory}, only); err != nil {
		t.Fatal(err)
	}
}

// API authorization as AWS answers each form: a REST API with mixed
// methods lists only the method with no authorizer, IAM or API key; a
// private REST API is answered without reading its methods; an HTTP API
// route with a JWT authorizer is not open; of a WebSocket API only
// $connect counts.
func TestAPIAuthForms(t *testing.T) {
	h, shapes, _ := shapedHarness(t)
	syncUnit(t, h, serviceAPIAuth)
	got := exposureResources(t, h, productionAccount)
	api := func(path string) model.Resource {
		return got[model.ARN("aws", "apigateway", testRegion, "", path)+"#auth"]
	}
	for _, check := range []struct {
		path, auth, endpoint, routes, count string
	}{
		{"/restapis/mixed", "none", "EDGE", "GET /orders", "1"},
		{"/restapis/priv", "required", "PRIVATE", "", "0"},
		{"/restapis/regional", "required", "REGIONAL", "", "0"},
		{"/apis/http1", "none", "REGIONAL", "POST /hook", "1"},
		{"/apis/ws1", "none", "REGIONAL", "$connect", "1"},
	} {
		record := api(check.path)
		if record.ARN == "" {
			t.Errorf("no answer for %s", check.path)
			continue
		}
		attributes := record.Attributes
		if attributes[model.AttrAuth] != check.auth || attributes[model.AttrEndpointType] != check.endpoint ||
			attributes[model.AttrOpenRoutes] != check.routes || attributes[model.AttrOpenRouteCount] != check.count {
			t.Errorf("%s = auth %q endpoint %q routes %q count %q; want %q %q %q %q", check.path, attributes[model.AttrAuth], attributes[model.AttrEndpointType],
				attributes[model.AttrOpenRoutes], attributes[model.AttrOpenRouteCount], check.auth, check.endpoint, check.routes, check.count)
		}
	}
	if shapes.privateRead != 0 {
		t.Errorf("the private API's methods were read %d times; a private API is reachable only from a VPC", shapes.privateRead)
	}
}

// The snapshot and image reads ask AWS for only the account's own items
// that every account may use: another account's public AMI or snapshot is
// never listed, and a snapshot shared with one named account is not
// public.
func TestShareReadsFilterAtTheSource(t *testing.T) {
	h, shapes, _ := shapedHarness(t)
	syncUnit(t, h, servicePublicImages)
	shapes.mu.Lock()
	defer shapes.mu.Unlock()
	for action, want := range map[string][]string{
		"DescribeSnapshots": {"Owner.1=self", "RestorableBy.1=all"},
		"DescribeImages":    {"Owner.1=self", "ExecutableBy.1=all"},
	} {
		forms := shapes.filters[action]
		if len(forms) != 1 {
			t.Fatalf("%s called %d times; want one filtered call", action, len(forms))
		}
		for _, parameter := range want {
			if !strings.Contains(forms[0], parameter) {
				t.Errorf("%s request %q; want %s", action, forms[0], parameter)
			}
		}
	}
}

// An image made public and then private again: the first read keeps a
// public share record, a later read that no longer lists it drops it.
// Between them, reads with the same answer commit no new generation:
// the record's checked time is not a change.
func TestPublicImageAnswers(t *testing.T) {
	h, _, clock := shapedHarness(t)
	record := model.ARN("aws", "ec2", testRegion, "", "image/"+fakeaws.WorldPublicImage) + "#share"
	h.fake.SetWorldImagePublic(true)
	syncUnit(t, h, servicePublicImages)
	if share := exposureResources(t, h, productionAccount)[record]; share.Attributes[model.AttrPublic] != "yes" {
		t.Fatalf("the public image's record = %+v; want public", share)
	}
	first := syncStatus(t, h, servicePublicImages)
	clock.Advance(6 * time.Hour)
	syncUnit(t, h, servicePublicImages)
	if second := syncStatus(t, h, servicePublicImages); !second.CommittedAt.Equal(first.CommittedAt) {
		t.Errorf("the same public image committed a new generation at %s (first at %s)", second.CommittedAt, first.CommittedAt)
	}
	clock.Advance(6 * time.Hour)
	h.fake.SetWorldImagePublic(false)
	syncUnit(t, h, servicePublicImages)
	if share, ok := exposureResources(t, h, productionAccount)[record]; ok {
		t.Fatalf("the image made private keeps %+v; want no share record", share)
	}
}

// passShare is how many of a capped read's reads a run gives its first
// pass after its first run (which reads only pass items, the whole cap):
// three quarters of the cap, the rest going to items outside it.
const passShare = maxSnapshotReads - maxSnapshotReads/4

// passRead is how many of items a first pass has attempted after run runs,
// and passRuns how many runs it takes: within ceil(items / passShare).
func passRead(items, run int) int { return min(items, maxSnapshotReads+(run-1)*passShare) }
func passRuns(items int) int      { return 1 + (items-maxSnapshotReads+passShare-1)/passShare }

// 5,000 manual database snapshots with 300 new ones every run: each run
// stays inside the inventory budget and names the read as capped (never
// complete while snapshots are unanswered). While the first pass over the
// 5,000 runs it moves on by three quarters of the cap every run, and ends
// within ceil(5000 / 75) runs; once it is over the rotation window takes
// its quarter of the cap again, moving on every run.
func TestFiveThousandSnapshotsWithThreeHundredNewPerRun(t *testing.T) {
	// It runs on its own fake clock, store and scheduler, so it can run
	// beside the other long simulations.
	t.Parallel()
	h := newHarness(t, fakeaws.ScenarioBadDeploy)
	total := 5000
	limit := passRuns(5000)
	if limit > (5000+passShare-1)/passShare {
		t.Fatalf("the pass takes %d runs; want within ceil(5000 / %d)", limit, passShare)
	}
	for run := 1; run <= limit+2; run++ {
		h.fake.SetDBSnapshots(total)
		before := h.fake.TotalRequests()
		window := snapshotWindow(h)
		snapshotRun(t, h)
		pages := (total + 99) / 100
		if sent := int(h.fake.TotalRequests() - before); run <= 3 && (sent != pages+1+maxSnapshotReads || sent > inventoryCallBudget) {
			t.Fatalf("run %d sent %d requests; want %d list pages, one cluster page and %d attribute reads, inside the budget of %d",
				run, sent, pages, maxSnapshotReads, inventoryCallBudget)
		}
		state := syncState(t, h, productionAccount, serviceDBSnapshots)
		capped := false
		for _, gap := range state.Gaps {
			capped = capped || (gap.Reason == model.GapCapped && gap.Total == total)
		}
		if !capped {
			t.Fatalf("run %d gaps = %+v; want capped of %d", run, state.Gaps, total)
		}
		pass := snapshotPass(t, h)
		switch {
		case run < limit:
			if read := pass.Attributes[model.AttrPassRead]; pass.State != "partial" || read != strconv.Itoa(passRead(5000, run)) {
				t.Fatalf("run %d: the first pass %q has %s snapshots attempted; want partial with %d", run, pass.State, read, passRead(5000, run))
			}
		case run == limit:
			if pass.State != "complete" {
				t.Fatalf("run %d: the first pass is %q; want complete within ceil(5000 / %d) runs", run, pass.State, passShare)
			}
		default:
			if moved := (snapshotWindow(h) - window + total) % total; moved < maxSnapshotReads/4 {
				t.Fatalf("run %d, the pass over: the rotation window moved %d; want at least its quarter, %d", run, moved, maxSnapshotReads/4)
			}
		}
		total += 300
	}
}

// snapshotPass is the snapshot read's stored first-pass record.
func snapshotPass(t *testing.T, h harness) model.Resource {
	t.Helper()
	return exposureResources(t, h, productionAccount)[model.ARN("aws", serviceDBSnapshots, testRegion, productionAccount, firstPassKind+"/"+serviceDBSnapshots)]
}

// snapshotShare is the stored share record of the world's index-th snapshot.
func snapshotShare(t *testing.T, h harness, index int) model.Resource {
	t.Helper()
	return exposureResources(t, h, productionAccount)[model.ARN("aws", "rds", testRegion, productionAccount, "snapshot:"+fakeaws.WorldDBSnapshot(index))+"#share"]
}

// A capped snapshot read keeps a stored first pass over the snapshots
// listed when it began: partial with how many have been attempted, then
// complete within ceil(300 / 75) runs, even with a snapshot whose read
// is always refused (attempted, a per-item gap) and a restart in the middle
// (the rotation kept in memory lost). Its start is stored once. A
// snapshot's first answer carries its first-pass time and creation time;
// a snapshot listed after the pass began is not part of it.
func TestCappedReadKeepsAStoredFirstPass(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetDBSnapshots(300)
	created := clock.Now().Add(-48 * time.Hour)
	h.fake.SetDBSnapshotCreated(250, created)
	h.fake.SetDBSnapshotRefused(7)
	started := clock.Now().UTC().Format(time.RFC3339)
	pass := func(when, state, read string) {
		t.Helper()
		record := snapshotPass(t, h)
		if record.State != state || record.Attributes[model.AttrPassRead] != read || record.Attributes[model.AttrPassStarted] != started {
			t.Fatalf("%s: first pass %+v %q; want %q with %q attempted, begun %s", when, record.Attributes, record.State, state, read, started)
		}
	}
	snapshotRun(t, h)
	pass("after the first run", "partial", strconv.Itoa(passRead(300, 1)))
	h.collector.rotationMu.Lock()
	h.collector.rotations = map[string]map[string]rotation{}
	h.collector.rotationMu.Unlock()
	clock.Advance(time.Hour)
	h.fake.SetDBSnapshots(301)
	snapshotRun(t, h)
	pass("after a restart and a second run", "partial", strconv.Itoa(passRead(300, 2)))
	clock.Advance(time.Hour)
	snapshotRun(t, h)
	pass("after a third run", "partial", strconv.Itoa(passRead(300, 3)))
	clock.Advance(time.Hour)
	snapshotRun(t, h)
	pass("after ceil(300 / 75) runs, a snapshot's read refused every time", "complete", "")
	if passRuns(300) != 4 {
		t.Fatalf("the pass over 300 takes %d runs; this test checks it at 4", passRuns(300))
	}
	if got := snapshotShare(t, h, 7); got.Attributes[model.AttrFirstPass] != "failed" {
		t.Fatalf("the snapshot whose read is refused = %+v; want attempted, failed", got.Attributes)
	}
	share := snapshotShare(t, h, 250)
	if share.Attributes[model.AttrFirstPass] == "" || share.Attributes[model.AttrFirstPass] != share.Attributes[model.AttrCheckedAt] ||
		share.Attributes[model.AttrCreatedAt] != created.Format(time.RFC3339) {
		t.Fatalf("snapshot 250's first answer = %+v; want its first-pass time and creation time", share.Attributes)
	}
	if got := snapshotShare(t, h, 300); got.Attributes == nil || got.Attributes[model.AttrFirstPass] != "" {
		t.Fatalf("a snapshot listed after the pass began = %+v; want an answer outside the pass", got.Attributes)
	}
}

// Snapshots arriving faster than the cap do not keep the first pass open:
// it covers the snapshots listed when it began and completes in exactly
// ceil(300 / 75) runs while 300 more come every run.
func TestFirstPassEndsWhileTheSetGrows(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	total := 300
	limit := passRuns(300)
	for run := 1; run <= limit; run++ {
		h.fake.SetDBSnapshots(total)
		snapshotRun(t, h)
		if record := snapshotPass(t, h); (record.State == "complete") != (run == limit) {
			t.Fatalf("first pass after run %d with 300 more each run = %+v %q; want complete at run %d", run, record.Attributes, record.State, limit)
		}
		total += 300
		clock.Advance(time.Hour)
	}
}

// Only an item's first answer is first-pass: a snapshot first read private
// in the pass and made public later reads as an ordinary change.
func TestLaterChangeIsNotFirstPass(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetDBSnapshots(150)
	snapshotRun(t, h)
	clock.Advance(time.Hour)
	snapshotRun(t, h)
	const index = 120
	first := snapshotShare(t, h, index)
	if first.Attributes[model.AttrFirstPass] == "" || first.Attributes[model.AttrFirstPass] != first.Attributes[model.AttrCheckedAt] {
		t.Fatalf("snapshot %d's first answer = %+v; want first-pass", index, first.Attributes)
	}
	clock.Advance(6 * time.Hour)
	h.fake.SetDBSnapshotPublic(index)
	name := fakeaws.WorldDBSnapshot(index)
	arn := model.ARN("aws", "rds", testRegion, productionAccount, "snapshot:"+name)
	change := model.Change{ID: "share-" + name, Time: clock.Now().Add(-time.Hour), Account: productionAccount, Region: testRegion, Service: "rds",
		EventName: "ModifyDBSnapshotAttribute", Resources: []string{arn}}
	if err := h.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: clock.Now().Add(-10 * time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	snapshotRun(t, h)
	later := snapshotShare(t, h, index)
	if later.Attributes[model.AttrPublic] != "yes" || later.Attributes[model.AttrFirstPass] == later.Attributes[model.AttrCheckedAt] {
		t.Fatalf("snapshot %d made public later = %+v; want public, not its first answer", index, later.Attributes)
	}
}

// apiAnswer is the stored authorization record of the world's index-th
// HTTP API.
func apiAnswer(t *testing.T, h harness, index int) model.Resource {
	t.Helper()
	return exposureResources(t, h, productionAccount)[model.ARN("aws", "apigateway", testRegion, "", "/apis/"+fakeaws.WorldHTTPAPI(index))+"#auth"]
}

// A first listing that stops partway for a passing reason leaves the pass
// open: the APIs the
// next run lists join it, as they existed all along, until a listing goes
// through; the pass then still ends within a bounded number of runs.
func TestFirstPassCoversWhatAFailedListingMissed(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetHTTPAPIs(120, 1, true)
	marker := model.ARN("aws", serviceAPIAuth, testRegion, productionAccount, firstPassKind+"/"+serviceAPIAuth)
	syncUnit(t, h, serviceAPIAuth)
	if record := exposureResources(t, h, productionAccount)[marker]; record.State != "partial" || record.Attributes[model.AttrPassListed] != "" {
		t.Fatalf("after a listing that stopped partway: %+v %q; want partial, not yet listed", record.Attributes, record.State)
	}
	h.fake.SetHTTPAPIs(120, 0, false)
	for run := 2; run <= 5; run++ {
		clock.Advance(time.Hour)
		syncUnit(t, h, serviceAPIAuth)
	}
	if record := exposureResources(t, h, productionAccount)[marker]; record.State != "complete" {
		t.Fatalf("after 5 runs: %+v %q; want complete", record.Attributes, record.State)
	}
	if got := apiAnswer(t, h, 110); got.Attributes[model.AttrFirstPass] == "" || got.Attributes[model.AttrFirstPass] != got.Attributes[model.AttrCheckedAt] {
		t.Fatalf("an API the first listing missed = %+v; want its first answer in the pass", got.Attributes)
	}
}

// A read that holds answers from before first passes were kept starts no
// pass: it counts as complete, and a change to one of its items is an
// ordinary change on the next run.
func TestStoredAnswersWithoutAPassStartNone(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetDBSnapshots(300)
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: serviceDBSnapshots}
	var answers []model.Resource
	for index := range 300 {
		name := fakeaws.WorldDBSnapshot(index)
		arn := model.ARN("aws", "rds", testRegion, productionAccount, "snapshot:"+name)
		answers = append(answers, model.Resource{ARN: arn + "#share", Service: serviceDBSnapshots, Type: model.SettingType, Account: productionAccount,
			Region: testRegion, Name: name, Attributes: map[string]string{model.AttrSubject: arn, model.AttrID: name, model.AttrKind: "db-snapshot",
				model.AttrPublic: "no", model.AttrCheckedAt: clock.Now().Add(-24 * time.Hour).Format(time.RFC3339)}})
	}
	if _, err := h.store.Writer(productionAccount).Commit(unit, snapshot.Candidate{Resources: answers}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(time.Hour)
	h.fake.SetDBSnapshotPublic(250)
	name := fakeaws.WorldDBSnapshot(250)
	arn := model.ARN("aws", "rds", testRegion, productionAccount, "snapshot:"+name)
	change := model.Change{ID: "share-" + name, Time: clock.Now().Add(-time.Hour), Account: productionAccount, Region: testRegion, Service: "rds",
		EventName: "ModifyDBSnapshotAttribute", Resources: []string{arn}}
	if err := h.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: clock.Now().Add(-48 * time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	snapshotRun(t, h)
	if record := snapshotPass(t, h); record.State != "complete" {
		t.Fatalf("first pass over answers stored before = %+v %q; want complete, no pass", record.Attributes, record.State)
	}
	if got := snapshotShare(t, h, 250); got.Attributes[model.AttrPublic] != "yes" || got.Attributes[model.AttrFirstPass] != "" {
		t.Fatalf("snapshot 250 changed after the upgrade = %+v; want public, an ordinary change", got.Attributes)
	}
}

// A listing refused partway is as listed as it will get: the pass covers
// what it listed, keeps the refusal as a gap, and ends within bounded runs
// though the refusal never clears.
func TestFirstPassEndsPastARefusedListing(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetHTTPAPIs(120, 1, false)
	marker := model.ARN("aws", serviceAPIAuth, testRegion, productionAccount, firstPassKind+"/"+serviceAPIAuth)
	for run := 1; run <= 4; run++ {
		syncUnit(t, h, serviceAPIAuth)
		clock.Advance(time.Hour)
	}
	// Complete at what was listed; the record keeps that the listing was
	// refused, so a later grant starts a pass for what it lists.
	if record := exposureResources(t, h, productionAccount)[marker]; record.State != "complete" || record.Attributes[model.AttrPassListed] != "refused" {
		t.Fatalf("first pass after 4 runs past a refused listing = %+v %q; want complete, listing refused", record.Attributes, record.State)
	}
	refused := false
	for _, gap := range syncState(t, h, productionAccount, serviceAPIAuth).Gaps {
		refused = refused || (gap.Operation == "GetApis" && gap.Reason == model.GapDenied)
	}
	if !refused {
		t.Fatalf("gaps = %+v; want the refused listing shown", syncState(t, h, productionAccount, serviceAPIAuth).Gaps)
	}
}

// While a first pass runs, a quarter of the cap stays with items outside
// it: a snapshot created after the connect and a change to a snapshot
// answered before are both read on the next run, the created one as an
// ordinary answer (it pages), and the pass still ends within
// ceil(300 / 75) runs.
func TestFirstPassLeavesRoomForItemsOutsideIt(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetDBSnapshots(300)
	snapshotRun(t, h)
	// Answered on the first run, in key order.
	const changedIndex = 1
	if got := snapshotShare(t, h, changedIndex); got.Attributes[model.AttrFirstPass] == "pending" || got.Attributes[model.AttrPublic] != "no" {
		t.Fatalf("snapshot %d after the first run = %+v; want answered private", changedIndex, got.Attributes)
	}
	clock.Advance(time.Hour)
	h.fake.SetDBSnapshots(301)
	h.fake.SetDBSnapshotCreated(300, clock.Now().Add(-10*time.Minute))
	h.fake.SetDBSnapshotPublic(300)
	h.fake.SetDBSnapshotPublic(changedIndex)
	name := fakeaws.WorldDBSnapshot(changedIndex)
	arn := model.ARN("aws", "rds", testRegion, productionAccount, "snapshot:"+name)
	change := model.Change{ID: "share-" + name, Time: clock.Now().Add(-45 * time.Minute), Account: productionAccount, Region: testRegion, Service: "rds",
		EventName: "ModifyDBSnapshotAttribute", Resources: []string{arn}}
	if err := h.store.AppendChanges(productionAccount, testRegion, []model.Change{change},
		[]changes.Interval{{From: clock.Now().Add(-48 * time.Hour), To: clock.Now()}}, ""); err != nil {
		t.Fatal(err)
	}
	snapshotRun(t, h)
	if got := snapshotShare(t, h, 300); got.Attributes[model.AttrPublic] != "yes" || got.Attributes[model.AttrFirstPass] != "" {
		t.Fatalf("a snapshot created after the connect = %+v; want read on the next run, outside the pass", got.Attributes)
	}
	if got := snapshotShare(t, h, changedIndex); got.Attributes[model.AttrPublic] != "yes" || got.Attributes[model.AttrFirstPass] == got.Attributes[model.AttrCheckedAt] {
		t.Fatalf("a changed snapshot answered before = %+v; want read on the next run, an ordinary change", got.Attributes)
	}
	for run := 3; run <= passRuns(300); run++ {
		clock.Advance(time.Hour)
		snapshotRun(t, h)
	}
	if record := snapshotPass(t, h); record.State != "complete" {
		t.Fatalf("first pass after %d runs = %+v %q; want complete", passRuns(300), record.Attributes, record.State)
	}
}

// A listing refused partway and later granted: the APIs it lists for the
// first time start a new first pass anchored at the grant read, so one
// created between the connect and the grant existed when that pass first
// read it and folds; the new pass ends within ceil(n / (3/4 cap)) runs;
// an API listed after it pages as usual.
func TestGrantedListingStartsANewFirstPass(t *testing.T) {
	clock := &fakeClock{now: time.Date(2026, 11, 25, 12, 0, 0, 0, time.UTC)}
	h := harnessAt(t, fakeaws.ScenarioBadDeploy, clock)
	h.fake.SetHTTPAPIs(120, 1, false)
	h.fake.SetHTTPAPICreated(110, clock.Now().Add(30*time.Minute))
	for run := 1; run <= 2; run++ {
		syncUnit(t, h, serviceAPIAuth)
		clock.Advance(time.Hour)
	}
	if got := apiAnswer(t, h, 110); got.Attributes != nil {
		t.Fatalf("an API the refused listing never listed = %+v; want none", got.Attributes)
	}
	// The permission is granted: the next run lists every API.
	granted := clock.Now().UTC().Format(time.RFC3339)
	h.fake.SetHTTPAPIs(120, 0, false)
	newPass := 20
	runs := (newPass + maxAPIReads - maxAPIReads/4 - 1) / (maxAPIReads - maxAPIReads/4)
	for run := 1; run <= runs; run++ {
		syncUnit(t, h, serviceAPIAuth)
		clock.Advance(time.Hour)
	}
	marker := exposureResources(t, h, productionAccount)[model.ARN("aws", serviceAPIAuth, testRegion, productionAccount, firstPassKind+"/"+serviceAPIAuth)]
	if marker.State != "complete" {
		t.Fatalf("the new first pass after %d runs = %+v %q; want complete", runs, marker.Attributes, marker.State)
	}
	for index := 100; index < 120; index++ {
		got := apiAnswer(t, h, index)
		if got.Attributes[model.AttrFirstPass] == "" || got.Attributes[model.AttrFirstPass] != got.Attributes[model.AttrCheckedAt] ||
			got.Attributes[model.AttrPassStarted] != granted {
			t.Fatalf("API %d first listed after the grant = %+v; want its first answer in a pass begun at %s", index, got.Attributes, granted)
		}
	}
	// Created between the connect and the grant: before its pass began.
	if created := apiAnswer(t, h, 110).Attributes[model.AttrCreatedAt]; created == "" || created >= granted {
		t.Fatalf("API 110 created at %q; want before the pass began at %s", created, granted)
	}
	// An API from the first listing keeps its own pass's start.
	if got := apiAnswer(t, h, 5); got.Attributes[model.AttrPassStarted] == granted {
		t.Fatalf("API 5, of the first pass = %+v; want its own pass's start", got.Attributes)
	}
	// An API listed after the new pass is not part of any pass: it pages.
	h.fake.SetHTTPAPIs(121, 0, false)
	syncUnit(t, h, serviceAPIAuth)
	if got := apiAnswer(t, h, 120); got.Attributes == nil || got.Attributes[model.AttrFirstPass] != "" {
		t.Fatalf("an API listed after the new pass = %+v; want an answer outside any pass", got.Attributes)
	}
}
