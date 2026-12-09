package rules

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// spareInterface answers DescribeNetworkInterfaces filtered by the ID of
// one interface the fake world does not hold, in the state the test sets: not yet
// created, detached, detached with an Elastic IP, attached to the world's
// instance with it, or attached without it. Every other request goes to
// the fake.
type spareInterface struct {
	next  http.RoundTripper
	id    string
	mu    sync.Mutex
	state string
}

// spareAttachment attaches the spare interface to the world's instance.
const spareAttachment = "<attachment><attachmentId>eni-attach-0fa1b2c3</attachmentId><instanceId>i-0123456789abcdef0</instanceId><status>attached</status></attachment>"

func (spare *spareInterface) set(state string) {
	spare.mu.Lock()
	defer spare.mu.Unlock()
	spare.state = state
}

func (spare *spareInterface) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Body != nil {
		body, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		request.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte("Action=DescribeNetworkInterfaces")) && bytes.Contains(body, []byte("Filter.1.Name=network-interface-id")) &&
			bytes.Contains(body, []byte("="+spare.id)) {
			spare.mu.Lock()
			state := spare.state
			spare.mu.Unlock()
			item := "<networkInterfaceId>" + spare.id + "</networkInterfaceId><subnetId>" + fakeaws.WorldSubnet + "</subnetId><vpcId>" + fakeaws.WorldVPC +
				"</vpcId><interfaceType>interface</interfaceType><groupSet><item><groupId>" + fakeaws.WorldAdminGroup + "</groupId></item></groupSet>"
			switch state {
			case "detached":
				item += "<status>available</status>"
			case "address":
				item += "<status>available</status><association><publicIp>203.0.113.77</publicIp></association>"
			case "attached":
				item += "<status>in-use</status><association><publicIp>203.0.113.77</publicIp></association>" + spareAttachment
			case "attached-private":
				item += "<status>in-use</status>" + spareAttachment
			}
			if state == "" {
				// Not created yet: a filter leaves it out.
				item = ""
			} else {
				item = "<item>" + item + "</item>"
			}
			answer := `<DescribeNetworkInterfacesResponse xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>spare</requestId><networkInterfaceSet>` +
				item + `</networkInterfaceSet></DescribeNetworkInterfacesResponse>`
			return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: http.Header{"Content-Type": {"text/xml"}},
				Body: io.NopCloser(strings.NewReader(answer)), Request: request}, nil
		}
	}
	return spare.next.RoundTrip(request)
}

// interfaceWorld is the fake world with one spare interface, a scheduler
// reading a change feed the test writes, and the internet-path rule.
type interfaceWorld struct {
	t         *testing.T
	scheduler *collect.Scheduler
	store     *snapshot.Store
	spare     *spareInterface
	mu        sync.Mutex
	now       time.Time
	feed      []model.Change
}

const (
	worldAccount = "111122223333"
	worldRegion  = "us-east-1"
	spareENI     = "eni-0fa1b2c3"
)

func newInterfaceWorld(t *testing.T) *interfaceWorld {
	world := &interfaceWorld{t: t, now: time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)}
	clock := func() time.Time {
		world.mu.Lock()
		defer world.mu.Unlock()
		return world.now
	}
	fake := fakeaws.New(t, fakeaws.ScenarioBadDeploy)
	fake.SetClock(clock)
	world.spare = &spareInterface{next: fake.HTTPClient().Transport, id: spareENI}
	world.store = snapshot.New(storage.NewMemory(), tenancy.DefaultOrgScope(), snapshot.WithClock(clock))
	collector := collect.New(world.store, limit.NewManager(1000), collect.WithHTTPClient(&http.Client{Transport: world.spare}), collect.WithRetries(0),
		collect.WithClock(clock), collect.WithSleep(func(context.Context, time.Duration) error { return nil }))
	target := collect.Target{AccountID: worldAccount, Regions: []string{worldRegion},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDCOLLECTORTEST", "collector-test-secret", "session-"+worldAccount)}
	world.scheduler = collect.NewScheduler(collector, func(context.Context) []collect.Target { return []collect.Target{target} },
		func() collect.Intervals { return collect.Intervals{} }, nil, collect.WithSchedulerClock(clock),
		collect.WithChangeFeed(func(_ context.Context, _ string, since, until time.Time) ([]model.Change, error) {
			world.mu.Lock()
			defer world.mu.Unlock()
			var out []model.Change
			for _, change := range world.feed {
				if change.Time.After(since) && !change.Time.After(until) {
					out = append(out, change)
				}
			}
			return out, nil
		}))
	return world
}

func (world *interfaceWorld) arn(resource string) string {
	return "arn:aws:ec2:" + worldRegion + ":" + worldAccount + ":" + resource
}

// event happens a minute from now, in AWS (the spare interface goes to
// state) and in the change feed, then one poll later (five minutes) the
// scheduler runs what is due.
func (world *interfaceWorld) event(state string, change model.Change) {
	world.mu.Lock()
	world.now = world.now.Add(time.Minute)
	change.ID, change.Time, change.Account, change.Region = change.EventName, world.now, worldAccount, worldRegion
	change.Service, change.EventSource = "ec2", "ec2.amazonaws.com"
	world.feed = append(world.feed, change)
	world.now = world.now.Add(4 * time.Minute)
	world.mu.Unlock()
	world.spare.set(state)
	world.scheduler.RunDue(context.Background())
}

// flagged is the spare interface as stored, and whether the internet-path
// rule finds a path to it.
func (world *interfaceWorld) flagged() (stored model.Resource, found bool) {
	world.t.Helper()
	result, err := world.store.Resources(context.Background(), snapshot.Query{Account: worldAccount})
	if err != nil {
		world.t.Fatal(err)
	}
	for _, resource := range result.Resources {
		if resource.ARN == world.arn("network-interface/"+spareENI) {
			stored = resource
		}
	}
	view, err := issues.NewSnapshotSource(world.store).View(context.Background(), worldAccount)
	if err != nil {
		world.t.Fatal(err)
	}
	for _, finding := range (internetPath{}).Evaluate(view) {
		found = found || strings.Contains(fmt.Sprintf("%+v", finding), spareENI)
	}
	return stored, found
}

// Someone puts a private instance's SSH port on the internet without a
// launch or a group change: an interface created in a public subnet with
// a group open on 22, an Elastic IP given to it while it is detached (the
// rule does not judge a detached interface), then attached to the
// instance. Each event re-reads the interface by ID on the next poll, so
// the internet path to port 22 is found on the poll after the attach, not
// at the next whole network read hours later.
func TestInterfaceGivenAnAddressThenAttachedIsFlaggedOnTheNextPoll(t *testing.T) {
	world := newInterfaceWorld(t)
	world.scheduler.RunDue(context.Background())
	if _, found := world.flagged(); found {
		t.Fatal("the internet path was found on an interface that does not exist yet")
	}
	eni := world.arn("network-interface/" + spareENI)
	world.event("detached", model.Change{EventName: "CreateNetworkInterface", Resources: []string{eni, world.arn("subnet/" + fakeaws.WorldSubnet)}})
	if stored, found := world.flagged(); stored.ARN == "" || stored.State != "available" || found {
		t.Fatalf("after the create the interface is stored as %+v (flagged %v); want it detached and not judged", stored, found)
	}
	world.event("address", model.Change{EventName: "AssociateAddress", Resources: []string{world.arn("elastic-ip/eipalloc-0fa1b2c3"), eni}})
	if stored, found := world.flagged(); stored.Attributes[model.AttrPublicIP] != "yes" || found {
		t.Fatalf("after the Elastic IP the interface is stored as %+v (flagged %v); want a detached interface with a public address, not judged", stored, found)
	}
	world.event("attached", model.Change{EventName: "AttachNetworkInterface", Resources: []string{eni, world.arn("instance/i-0123456789abcdef0")}})
	stored, found := world.flagged()
	if !found {
		t.Fatalf("on the poll after the attach the interface is stored as %+v and no internet path to port 22 was found", stored)
	}
	if stored.State != "in-use" {
		t.Errorf("the attached interface is stored as %+v; want in use", stored)
	}
}

// A private address with an Elastic IP on it is moved onto an instance's
// interface (AssignPrivateIpAddresses with AllowReassignment): AWS moves
// the Elastic IP with it, and no AssociateAddress event says so. The
// instance's interface sits in a public subnet with a group open on 22
// and had no public address, so nothing was flagged. The move re-reads the
// interface by ID on the next poll, and the internet path is found then.
func TestPrivateAddressMovedWithItsElasticIPIsFlaggedOnTheNextPoll(t *testing.T) {
	world := newInterfaceWorld(t)
	world.scheduler.RunDue(context.Background())
	eni := world.arn("network-interface/" + spareENI)
	world.event("attached-private", model.Change{EventName: "AttachNetworkInterface", Resources: []string{eni, world.arn("instance/i-0123456789abcdef0")}})
	if stored, found := world.flagged(); stored.State != "in-use" || stored.Attributes[model.AttrPublicIP] == "yes" || found {
		t.Fatalf("before the move the interface is stored as %+v (flagged %v); want it in use with no public address, not flagged", stored, found)
	}
	world.event("attached", model.Change{EventName: "AssignPrivateIpAddresses", Resources: []string{eni},
		Fields: map[string]string{changes.FieldAllowReassignment: "true"}})
	stored, found := world.flagged()
	if !found {
		t.Fatalf("on the poll after the address moved the interface is stored as %+v and no internet path to port 22 was found", stored)
	}
	if stored.Attributes[model.AttrPublicIP] != "yes" {
		t.Errorf("the interface the address moved to is stored as %+v; want it with a public address", stored)
	}
}
