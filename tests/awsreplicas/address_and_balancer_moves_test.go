package awsreplicas

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/issues"
	"github.com/VersusControl/versus-incident/pkg/aws/rules"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// busyBalancer is one Application Load Balancer the busy network's
// load balancing API answers with: its groups, subnets and listeners.
type busyBalancer struct {
	name, scheme string
	groups       []string
	subnets      []string
	ports        []int
}

// balancerView answers the load balancing API of the busy network's Region
// with its own load balancers and no target groups (so the load balancer
// read stays on the health cadence), and passes every other call to the
// busy network's view.
type balancerView struct {
	busy    busyView
	account string
	region  string

	mu        sync.Mutex
	balancers map[string]*busyBalancer
	reads     []time.Time // DescribeLoadBalancers answered
	clock     func() time.Time
}

func (v *balancerView) arn(name string) string {
	return "arn:aws:elasticloadbalancing:" + v.region + ":" + v.account + ":loadbalancer/app/" + name + "/0b05e00000000001"
}

func (v *balancerView) mutate(change func(balancers map[string]*busyBalancer)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	change(v.balancers)
}

func (v *balancerView) readsSince(from time.Time) []time.Time {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []time.Time
	for _, at := range v.reads {
		if !at.Before(from) {
			out = append(out, at)
		}
	}
	return out
}

func (v *balancerView) RoundTrip(request *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(request.URL.Host, "elasticloadbalancing."+v.region+".") || request.Body == nil {
		return v.busy.RoundTrip(request)
	}
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	_ = request.Body.Close()
	request.Body = io.NopCloser(bytes.NewReader(body))
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return v.busy.RoundTrip(request)
	}
	action := values.Get("Action")
	inner, ok := v.answer(action, values)
	if !ok {
		return v.busy.RoundTrip(request)
	}
	answer := `<` + action + `Response xmlns="http://elasticloadbalancing.amazonaws.com/doc/2015-12-01/"><` + action + `Result>` + inner +
		`</` + action + `Result><ResponseMetadata><RequestId>busy-balancer</RequestId></ResponseMetadata></` + action + `Response>`
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"text/xml"}}, Body: io.NopCloser(strings.NewReader(answer)),
		ContentLength: int64(len(answer)), Request: request}, nil
}

// answer is the result element of one load balancing call this view
// answers, and false for a call it passes on.
func (v *balancerView) answer(action string, values url.Values) (string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	inner := ""
	switch action {
	case "DescribeLoadBalancers":
		v.reads = append(v.reads, v.clock())
		members := ""
		for _, lb := range v.balancers {
			zones, groups := "", ""
			for index, subnet := range lb.subnets {
				zones += "<member>" + xmlField("ZoneName", fmt.Sprintf("%s%c", v.region, 'a'+index)) + xmlField("SubnetId", subnet) + "</member>"
			}
			for _, group := range lb.groups {
				groups += "<member>" + group + "</member>"
			}
			members += "<member>" + xmlField("LoadBalancerArn", v.arn(lb.name)) + xmlField("DNSName", lb.name+".elb.example") +
				xmlField("LoadBalancerName", lb.name) + xmlField("Scheme", lb.scheme) + xmlField("VpcId", busyVPC) +
				"<State><Code>active</Code></State>" + xmlField("Type", "application") + xmlField("IpAddressType", "ipv4") +
				"<AvailabilityZones>" + zones + "</AvailabilityZones><SecurityGroups>" + groups + "</SecurityGroups></member>"
		}
		inner = "<LoadBalancers>" + members + "</LoadBalancers>"
	case "DescribeListeners":
		members := ""
		for _, lb := range v.balancers {
			if v.arn(lb.name) != values.Get("LoadBalancerArn") {
				continue
			}
			for _, port := range lb.ports {
				members += "<member>" + xmlField("ListenerArn", fmt.Sprintf("%s/listener/app/%s/0b05e00000000001/0b05e0000000%04d", strings.Split(v.arn(lb.name), ":loadbalancer/")[0], lb.name, port)) +
					xmlField("LoadBalancerArn", v.arn(lb.name)) + xmlField("Port", fmt.Sprint(port)) + xmlField("Protocol", "TCP") + "</member>"
			}
		}
		inner = "<Listeners>" + members + "</Listeners>"
	case "DescribeTargetGroups":
		inner = "<TargetGroups></TargetGroups>"
	default:
		return "", false
	}
	return inner, true
}

// TestAWSMovedAddressAndBalancerGroupsFlaggedOnTheNextPoll runs one
// account's Region on the shipped cadences and the 20,000-call target, into
// Postgres, with the real collector, scheduler and internet-path rule:
//
//   - a secondary private address with an Elastic IP moved onto another
//     interface (AssignPrivateIpAddresses with allowReassignment, the
//     Elastic IP moving with it as EC2 does) in a public subnet with a group
//     open on 5432: flagged on the next poll, read by the interface's ID;
//     the same call without allowReassignment reads nothing;
//   - an internet-facing load balancer with a 5432 listener behind a closed
//     group given a group open to the world (SetSecurityGroups) right after
//     its health read: flagged on the next poll, not on the next health
//     read 10 minutes later.
func TestAWSMovedAddressAndBalancerGroupsFlaggedOnTheNextPoll(t *testing.T) {
	dsn, out := busyDir(t, "address-balancer-moves")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioBadDeploy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	const account, region = "111122223333", "us-east-1"
	clock := &dayClock{now: time.Now().UTC().Truncate(time.Hour)}
	fake.SetClock(clock.Now)
	net := newBusyNet(account, region, clock.Now, fake.HTTPClient().Transport)
	const (
		holderENI = "eni-0b05e0000000e0101" // holds the secondary address and its Elastic IP
		targetENI = "eni-0b05e0000000e0102" // receives it: public subnet, 5432 open
		quietENI  = "eni-0b05e0000000e0103" // a plain address taken, no reassignment
	)
	dbGroup, closedGroup, openGroup := busyServiceGroup(1), busyServiceGroup(2), busyServiceGroup(3)
	net.mutate(func(n *busyNet) {
		n.groups[dbGroup][5432] = true
		n.groups[openGroup][5432] = true
		n.interfaces[holderENI] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{busyNodeGroup}, instance: "i-0b05e00000a000101", public: true}
		n.interfaces[targetENI] = &busyInterface{subnet: busyPublicSubnet, groups: []string{dbGroup}, instance: "i-0b05e00000a000102"}
		n.interfaces[quietENI] = &busyInterface{subnet: busyPublicSubnet, groups: []string{busyNodeGroup}, instance: "i-0b05e00000a000103"}
	})
	balancers := &balancerView{busy: busyView{net: net}, account: account, region: region, clock: clock.Now,
		balancers: map[string]*busyBalancer{"db-edge": {name: "db-edge", scheme: "internet-facing", groups: []string{closedGroup},
			subnets: []string{busyPublicSubnet}, ports: []int{5432}}}}
	r := newBusyReplica(t, dsn, clock, balancers, account, region, true)
	internetPath := func() issues.Rule {
		for _, rule := range rules.All() {
			if rule.ID() == "internet-path-sensitive-port" {
				return rule
			}
		}
		t.Fatal("no internet path rule")
		return nil
	}()
	source := issues.NewSnapshotSource(r.store)
	flagged := func(words ...string) (bool, string) {
		view, err := source.View(context.Background(), account)
		if err != nil {
			t.Fatal(err)
		}
		var titles []string
		for _, finding := range internetPath.Evaluate(view) {
			text := finding.Owner + " " + finding.Title
			for _, evidence := range finding.Evidence {
				text += " " + evidence.Text
			}
			titles = append(titles, finding.Owner+": "+finding.Title)
			all := true
			for _, word := range words {
				all = all && strings.Contains(text, word)
			}
			if all {
				return true, finding.Title
			}
		}
		return false, strings.Join(titles, " | ")
	}
	tick := func(duration time.Duration, each func()) {
		for end := clock.Now().Add(duration); clock.Now().Before(end); clock.Advance(10 * time.Second) {
			r.scheduler.RunDue(context.Background())
			if each != nil {
				each()
			}
		}
	}
	until := func(budget time.Duration, check func() bool) (time.Duration, bool) {
		from := clock.Now()
		var at time.Duration
		held := false
		tick(budget, func() {
			if !held && check() {
				held, at = true, clock.Now().Sub(from)
			}
		})
		return at, held
	}
	ec2Event := func(name string, request map[string]any) busyEvent {
		return busyEvent{name: name, source: "ec2.amazonaws.com", request: request, response: map[string]any{"_return": true}, userAgent: "aws-cli/2.17"}
	}
	nextPoll := 6 * time.Minute
	var problems []string
	var rows []map[string]any
	record := func(what string, at time.Duration, held bool, budget time.Duration, detail string) {
		rows = append(rows, map[string]any{"check": what, "ok": held, "after": at.String(), "budget": budget.String(), "detail": detail})
		if !held {
			problems = append(problems, fmt.Sprintf("%s: not within %s (%s)", what, budget, detail))
		}
	}

	tick(90*time.Minute, nil) // the first read and its catch-up
	if ok, title := flagged(targetENI); ok {
		problems = append(problems, "the interface without a public address is flagged before the move: "+title)
	}
	if ok, title := flagged("db-edge"); ok {
		problems = append(problems, "the load balancer behind a closed group is flagged before its groups change: "+title)
	}

	// 1. A private address taken without reassignment reads nothing.
	net.take()
	quietFrom := clock.Now()
	net.deliver(ec2Event("AssignPrivateIpAddresses", map[string]any{"networkInterfaceId": quietENI, "secondaryPrivateIpAddressCount": 1}))
	tick(nextPoll, nil)
	quietReads := net.interfaceReadsNaming(quietENI, quietFrom)
	quietCalls := net.take()
	record("address taken without reassignment reads nothing by ID", 0, len(quietReads) == 0, nextPoll,
		fmt.Sprintf("reads naming it %v; calls %v", clockTimes(quietReads), quietCalls))

	// 2. The secondary address and its Elastic IP move onto the target.
	tick(4*time.Minute, nil)
	net.take()
	moveFrom := clock.Now()
	net.mutate(func(n *busyNet) {
		n.interfaces[holderENI].public = false
		n.interfaces[targetENI].public = true
	})
	net.deliver(ec2Event("AssignPrivateIpAddresses", map[string]any{"networkInterfaceId": targetENI,
		"privateIpAddressesSet": map[string]any{"item": []any{map[string]any{"privateIpAddress": "10.0.11.50"}}}, "allowReassignment": true}))
	var title string
	at, held := until(nextPoll, func() bool { var ok bool; ok, title = flagged(targetENI); return ok })
	moveReads := net.interfaceReadsNaming(targetENI, moveFrom)
	moveCalls := net.take()
	record("Elastic IP moved with a reassigned private address: interface flagged on the next poll", at, held, nextPoll,
		fmt.Sprintf("%s; reads naming the interface %v; calls %v", title, clockTimes(moveReads), moveCalls))
	if len(moveReads) == 0 {
		problems = append(problems, fmt.Sprintf("the reassignment was not read by the interface's ID (calls %v)", moveCalls))
	}

	// 3. The load balancer's groups changed right after its health read.
	tick(4*time.Minute, nil)
	lastRead := func() time.Time {
		reads := balancers.readsSince(time.Time{})
		if len(reads) == 0 {
			return time.Time{}
		}
		return reads[len(reads)-1]
	}
	before := lastRead()
	for waited := time.Duration(0); !lastRead().After(before) && waited < time.Hour; waited += 10 * time.Second {
		tick(10*time.Second, nil)
	}
	healthReadAt := lastRead()
	tick(time.Minute, nil)
	setAt := clock.Now()
	balancers.mutate(func(all map[string]*busyBalancer) { all["db-edge"].groups = []string{openGroup} })
	net.deliver(busyEvent{name: "SetSecurityGroups", source: "elasticloadbalancing.amazonaws.com", userAgent: "aws-cli/2.17",
		request:  map[string]any{"loadBalancerArn": balancers.arn("db-edge"), "securityGroups": []any{openGroup}},
		response: map[string]any{"securityGroupIds": []any{openGroup}}})
	at, held = until(nextPoll, func() bool { var ok bool; ok, title = flagged("db-edge"); return ok })
	balancerReads := balancers.readsSince(setAt)
	readOffsets := make([]string, 0, len(balancerReads))
	for _, read := range balancerReads {
		readOffsets = append(readOffsets, read.Sub(setAt).String())
	}
	record("internet-facing load balancer given an open group (SetSecurityGroups): flagged on the next poll", at, held, nextPoll,
		fmt.Sprintf("%s; set %s after the health read; load balancer reads after the change at %v", title, setAt.Sub(healthReadAt), readOffsets))

	out.put("address_balancer_moves", map[string]any{"checks": rows, "problems": problems, "quiet_calls": quietCalls, "move_calls": moveCalls,
		"move_reads_naming_target": clockTimes(moveReads), "balancer_reads_after_set": readOffsets, "set_after_health_read": setAt.Sub(healthReadAt).String()})
	for _, problem := range problems {
		t.Error(problem)
	}
}
