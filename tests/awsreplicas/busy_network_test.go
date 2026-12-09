package awsreplicas

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/credentials"

	"github.com/VersusControl/versus-incident/pkg/aws/callcost"
	"github.com/VersusControl/versus-incident/pkg/aws/collect"
	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
	"github.com/VersusControl/versus-incident/pkg/storage"
	"github.com/VersusControl/versus-incident/pkg/tenancy"
	"github.com/VersusControl/versus-incident/tests/fakeaws"
)

// busyNet is the network of a busy account whose nodes churn: security
// groups, route tables with their subnets, subnets and network interfaces
// that the test changes, and the account's CloudTrail feed. It answers
// those EC2 reads (by ID or filter, as EC2 does) and LookupEvents itself;
// every other call goes to the fake AWS world.
type busyNet struct {
	account, region string
	clock           func() time.Time
	next            http.RoundTripper

	mu         sync.Mutex
	groups     map[string]map[int]bool // group ID -> ports open to 0.0.0.0/0
	tables     map[string]*busyTable
	interfaces map[string]*busyInterface
	events     []busyEvent // in the order they were delivered
	eventSeq   int
	calls      map[string]int // "Action" or "Action/filtered"
	// filtered records the security group IDs each filtered
	// DescribeSecurityGroups asked for, with when.
	filtered []filteredRead
	// hook, when set, runs once on the matching request after its answer
	// was built and before it is returned: the other replica's read can
	// run in between.
	hook busyHook
	// refused are interface IDs EC2 answers as malformed whenever a read
	// names them (by ID or by filter), failing the whole call.
	refused map[string]bool
	// interfaceReads records the IDs each filtered or by-ID interface read
	// asked for, with when.
	interfaceReads []filteredRead
}

type busyHook struct {
	match func(action string, values url.Values) bool
	run   func()
}

type filteredRead struct {
	at  time.Time
	ids []string
}

type busyTable struct {
	igw     bool
	main    bool
	subnets map[string]bool
}

type busyInterface struct {
	subnet   string
	groups   []string
	instance string
	public   bool
	// detached interfaces report status available; ipv6 holds an IPv6
	// address; requester names the service that created it (a Fargate
	// task's interface is ECS's).
	detached  bool
	ipv6      bool
	requester string
}

type busyEvent struct {
	id, name, source string
	at, delivered    time.Time
	request          map[string]any
	response         map[string]any
	resources        []string
	userAgent        string
	principal        string
	// errorCode marks a failed call (Client.DryRunOperation for a dry run).
	errorCode string
}

const (
	busyVPC           = "vpc-0b05e000000000001"
	busyPublicSubnet  = "subnet-0b05e0000000000a1"
	busyPrivateSubnet = "subnet-0b05e0000000000b1"
	busyPublicTable   = "rtb-0b05e0000000000a1"
	busyPrivateTable  = "rtb-0b05e0000000000b1"
	busyNodeGroup     = "sg-0b05e000000000d01"
	busyAdminGroup    = "sg-0b05e000000000ad1"
	busyPublicGroup   = "sg-0b05e0000000000f1"
)

func newBusyNet(account, region string, clock func() time.Time, next http.RoundTripper) *busyNet {
	n := &busyNet{account: account, region: region, clock: clock, next: next,
		groups: map[string]map[int]bool{
			busyNodeGroup:   {},
			busyAdminGroup:  {22: true},
			busyPublicGroup: {443: true},
		},
		tables: map[string]*busyTable{
			busyPublicTable:  {igw: true, subnets: map[string]bool{busyPublicSubnet: true}},
			busyPrivateTable: {main: true, subnets: map[string]bool{busyPrivateSubnet: true}},
		},
		interfaces: map[string]*busyInterface{}, calls: map[string]int{}, refused: map[string]bool{}}
	for index := range 5 {
		n.groups[busyServiceGroup(index)] = map[int]bool{}
	}
	return n
}

// busyENIShaped reports an interface ID of the shape EC2 issues: eni-, then
// 8 or 17 lowercase hex digits.
func busyENIShaped(id string) bool {
	rest, ok := strings.CutPrefix(id, "eni-")
	if !ok || len(rest) != 8 && len(rest) != 17 {
		return false
	}
	for _, r := range rest {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// interfaceReadsNaming lists when a filtered or by-ID interface read asked
// for id.
func (n *busyNet) interfaceReadsNaming(id string, from time.Time) []time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []time.Time
	for _, read := range n.interfaceReads {
		if read.at.Before(from) {
			continue
		}
		for _, asked := range read.ids {
			if asked == id {
				out = append(out, read.at)
				break
			}
		}
	}
	return out
}

func busyServiceGroup(index int) string { return fmt.Sprintf("sg-0b05e0000000c%04d", index) }

func (n *busyNet) arn(kind, id string) string {
	return "arn:aws:ec2:" + n.region + ":" + n.account + ":" + kind + "/" + id
}

// mutate changes the network under the lock.
func (n *busyNet) mutate(change func(n *busyNet)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	change(n)
}

// deliver makes CloudTrail serve one event from now on, stamped at.
func (n *busyNet) deliver(event busyEvent) string {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.eventSeq++
	if event.id == "" {
		event.id = fmt.Sprintf("busy-%07d", n.eventSeq)
	}
	event.delivered = n.clock()
	if event.at.IsZero() {
		event.at = event.delivered
	}
	event.at = event.at.UTC().Truncate(time.Second)
	if event.principal == "" {
		event.principal = "arn:aws:sts::" + n.account + ":assumed-role/KarpenterControllerRole/1700000000000000000"
	}
	n.events = append(n.events, event)
	return event.id
}

func (n *busyNet) take() map[string]int {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := n.calls
	n.calls = map[string]int{}
	return out
}

// groupReadsNaming lists when a filtered security group read asked for id.
func (n *busyNet) groupReadsNaming(id string, from time.Time) []time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	var out []time.Time
	for _, read := range n.filtered {
		if read.at.Before(from) {
			continue
		}
		for _, asked := range read.ids {
			if asked == id {
				out = append(out, read.at)
				break
			}
		}
	}
	return out
}

// view is the transport one replica uses: hooks fire only on views that
// carry them, so the other replica's reads never re-enter the hook.
type busyView struct {
	net   *busyNet
	hooks bool
}

func (v busyView) RoundTrip(request *http.Request) (*http.Response, error) {
	n := v.net
	host := request.URL.Host
	var body []byte
	if request.Body != nil {
		read, err := io.ReadAll(request.Body)
		if err != nil {
			return nil, err
		}
		_ = request.Body.Close()
		body = read
		request.Body = io.NopCloser(bytes.NewReader(body))
	}
	if strings.HasPrefix(host, "cloudtrail.") && strings.Contains(request.Header.Get("X-Amz-Target"), "LookupEvents") {
		region := strings.Split(host, ".")[1]
		return n.lookupEvents(request, body, region), nil
	}
	if !strings.HasPrefix(host, "ec2."+n.region+".") {
		// Other Regions keep the fake world's network.
		return n.next.RoundTrip(request)
	}
	values, err := url.ParseQuery(string(body))
	if err != nil {
		return n.next.RoundTrip(request)
	}
	action := values.Get("Action")
	var answer *http.Response
	n.mu.Lock()
	switch action {
	case "DescribeSecurityGroups":
		answer = n.securityGroups(request, values)
	case "DescribeRouteTables":
		answer = n.routeTables(request, values)
	case "DescribeSubnets":
		answer = n.subnets(request)
	case "DescribeNetworkInterfaces":
		answer = n.networkInterfaces(request, values)
	}
	var run func()
	if answer != nil && v.hooks && n.hook.match != nil && n.hook.match(action, values) {
		run = n.hook.run
		n.hook = busyHook{}
	}
	n.mu.Unlock()
	if answer == nil {
		return n.next.RoundTrip(request)
	}
	if run != nil {
		run()
	}
	return answer, nil
}

func filterValues(values url.Values, name string) []string {
	var out []string
	for index := 1; ; index++ {
		key := "Filter." + strconv.Itoa(index)
		got := values.Get(key + ".Name")
		if got == "" {
			return out
		}
		if got != name {
			continue
		}
		for value := 1; ; value++ {
			item := values.Get(key + ".Value." + strconv.Itoa(value))
			if item == "" {
				break
			}
			out = append(out, item)
		}
	}
}

func listValues(values url.Values, prefix string) []string {
	var out []string
	for index := 1; ; index++ {
		item := values.Get(prefix + "." + strconv.Itoa(index))
		if item == "" {
			return out
		}
		out = append(out, item)
	}
}

func xmlField(element, value string) string {
	return "<" + element + ">" + html.EscapeString(value) + "</" + element + ">"
}

func ec2Answer(request *http.Request, action, inner string) *http.Response {
	body := `<` + action + `Response xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>busy-net</requestId>` + inner + `</` + action + `Response>`
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)), Request: request}
}

func ec2Error(request *http.Request, code, message string) *http.Response {
	body := `<Response><Errors><Error><Code>` + code + `</Code><Message>` + html.EscapeString(message) + `</Message></Error></Errors><RequestID>busy-net</RequestID></Response>`
	return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)), Request: request}
}

func sortedKeys[V any](items map[string]V) []string {
	out := make([]string, 0, len(items))
	for key := range items {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// securityGroups answers DescribeSecurityGroups, by group-id filter when
// one is given. The caller holds n.mu.
func (n *busyNet) securityGroups(request *http.Request, values url.Values) *http.Response {
	ids := filterValues(values, "group-id")
	if len(ids) > 0 {
		n.calls["DescribeSecurityGroups/filtered"]++
		n.filtered = append(n.filtered, filteredRead{at: n.clock(), ids: ids})
	} else {
		n.calls["DescribeSecurityGroups"]++
	}
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	items := ""
	for _, id := range sortedKeys(n.groups) {
		if len(ids) > 0 && !wanted[id] {
			continue
		}
		permissions := ""
		ports := make([]int, 0, len(n.groups[id]))
		for port := range n.groups[id] {
			ports = append(ports, port)
		}
		sort.Ints(ports)
		for _, port := range ports {
			permissions += `<item>` + xmlField("ipProtocol", "tcp") + xmlField("fromPort", strconv.Itoa(port)) + xmlField("toPort", strconv.Itoa(port)) +
				`<ipRanges><item>` + xmlField("cidrIp", "0.0.0.0/0") + `</item></ipRanges></item>`
		}
		items += `<item>` + xmlField("ownerId", n.account) + xmlField("groupId", id) + xmlField("groupName", id) + xmlField("vpcId", busyVPC) +
			`<ipPermissions>` + permissions + `</ipPermissions></item>`
	}
	return ec2Answer(request, "DescribeSecurityGroups", `<securityGroupInfo>`+items+`</securityGroupInfo>`)
}

// routeTables answers DescribeRouteTables. The caller holds n.mu.
func (n *busyNet) routeTables(request *http.Request, values url.Values) *http.Response {
	ids := filterValues(values, "route-table-id")
	if len(ids) > 0 {
		n.calls["DescribeRouteTables/filtered"]++
	} else {
		n.calls["DescribeRouteTables"]++
	}
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	items := ""
	for _, id := range sortedKeys(n.tables) {
		if len(ids) > 0 && !wanted[id] {
			continue
		}
		table := n.tables[id]
		associations := ""
		if table.main {
			associations += `<item>` + xmlField("routeTableAssociationId", "rtbassoc-main-"+id) + xmlField("routeTableId", id) + xmlField("main", "true") + `</item>`
		}
		for _, subnet := range sortedKeys(table.subnets) {
			associations += `<item>` + xmlField("routeTableAssociationId", "rtbassoc-"+subnet) + xmlField("routeTableId", id) +
				xmlField("subnetId", subnet) + xmlField("main", "false") + `</item>`
		}
		routes := `<item>` + xmlField("destinationCidrBlock", "10.20.0.0/16") + xmlField("gatewayId", "local") + `</item>`
		if table.igw {
			routes += `<item>` + xmlField("destinationCidrBlock", "0.0.0.0/0") + xmlField("gatewayId", "igw-0b05e000000000001") + `</item>`
		} else {
			routes += `<item>` + xmlField("destinationCidrBlock", "0.0.0.0/0") + xmlField("natGatewayId", "nat-0b05e000000000001") + `</item>`
		}
		items += `<item>` + xmlField("routeTableId", id) + xmlField("vpcId", busyVPC) + `<associationSet>` + associations + `</associationSet>` +
			`<routeSet>` + routes + `</routeSet></item>`
	}
	return ec2Answer(request, "DescribeRouteTables", `<routeTableSet>`+items+`</routeTableSet>`)
}

// subnets answers DescribeSubnets. The caller holds n.mu.
func (n *busyNet) subnets(request *http.Request) *http.Response {
	n.calls["DescribeSubnets"]++
	items := ""
	for _, subnet := range [][2]string{{busyPublicSubnet, "10.20.1.0/24"}, {busyPrivateSubnet, "10.20.2.0/24"}} {
		items += `<item>` + xmlField("subnetId", subnet[0]) + xmlField("vpcId", busyVPC) + xmlField("state", "available") +
			xmlField("availabilityZone", n.region+"a") + xmlField("cidrBlock", subnet[1]) + `</item>`
	}
	return ec2Answer(request, "DescribeSubnets", `<subnetSet>`+items+`</subnetSet>`)
}

// networkInterfaces answers DescribeNetworkInterfaces: by ID (the whole
// call fails naming an unknown one, as EC2 does), by attached instance, or
// all. The caller holds n.mu.
func (n *busyNet) networkInterfaces(request *http.Request, values url.Values) *http.Response {
	ids := listValues(values, "NetworkInterfaceId")
	byFilter := filterValues(values, "network-interface-id")
	instances := filterValues(values, "attachment.instance-id")
	switch {
	case len(ids) > 0:
		n.calls["DescribeNetworkInterfaces/ids"]++
	case len(byFilter) > 0:
		n.calls["DescribeNetworkInterfaces/filtered"]++
	case len(instances) > 0:
		n.calls["DescribeNetworkInterfaces/instances"]++
	default:
		n.calls["DescribeNetworkInterfaces"]++
	}
	if asked := append(append([]string(nil), ids...), byFilter...); len(asked) > 0 {
		n.interfaceReads = append(n.interfaceReads, filteredRead{at: n.clock(), ids: asked})
	}
	// EC2 refuses a read naming an ID that is not an interface ID, by ID
	// or by filter alike, and names one of them.
	for _, id := range append(append([]string(nil), ids...), byFilter...) {
		if !busyENIShaped(id) || n.refused[id] {
			return ec2Error(request, "InvalidNetworkInterfaceId.Malformed", "Invalid id: \""+id+"\" (expecting \"eni-...\")")
		}
	}
	var missing []string
	for _, id := range ids {
		if n.interfaces[id] == nil {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		// EC2 names one unknown ID per answer.
		return ec2Error(request, "InvalidNetworkInterfaceID.NotFound", "The networkInterface ID '"+missing[0]+"' does not exist")
	}
	wantedIDs, wantedInstances := map[string]bool{}, map[string]bool{}
	for _, id := range append(append([]string(nil), ids...), byFilter...) {
		wantedIDs[id] = true
	}
	for _, id := range instances {
		wantedInstances[id] = true
	}
	items := ""
	for _, id := range sortedKeys(n.interfaces) {
		eni := n.interfaces[id]
		if len(ids)+len(byFilter) > 0 && !wantedIDs[id] || len(instances) > 0 && !wantedInstances[eni.instance] {
			continue
		}
		status := "in-use"
		if eni.detached {
			status = "available"
		}
		groups := ""
		for _, group := range eni.groups {
			groups += `<item>` + xmlField("groupId", group) + `</item>`
		}
		item := xmlField("networkInterfaceId", id) + xmlField("subnetId", eni.subnet) + xmlField("vpcId", busyVPC) +
			xmlField("availabilityZone", n.region+"a") + xmlField("status", status) + xmlField("interfaceType", "interface") +
			`<groupSet>` + groups + `</groupSet>`
		if eni.requester != "" {
			item += xmlField("requesterId", eni.requester) + xmlField("requesterManaged", "true")
		}
		if eni.instance != "" && !eni.detached {
			item += `<attachment>` + xmlField("instanceId", eni.instance) + xmlField("deviceIndex", "0") + xmlField("status", "attached") + `</attachment>`
		}
		if eni.ipv6 {
			item += `<ipv6AddressesSet><item>` + xmlField("ipv6Address", "2600:1f18:0:b05e::"+strconv.Itoa(len(id))) + `</item></ipv6AddressesSet>`
		}
		if eni.public {
			item += `<association>` + xmlField("publicIp", "198.51.100."+strconv.Itoa(len(id)%200+1)) + `</association>`
		}
		items += `<item>` + item + `</item>`
	}
	return ec2Answer(request, "DescribeNetworkInterfaces", `<networkInterfaceSet>`+items+`</networkInterfaceSet>`)
}

func (n *busyNet) lookupEvents(request *http.Request, body []byte, region string) *http.Response {
	var fields map[string]any
	_ = json.Unmarshal(body, &fields)
	timeOf := func(key string) (time.Time, bool) {
		value, ok := fields[key].(float64)
		if !ok {
			return time.Time{}, false
		}
		return time.Unix(0, int64(value*1e9)).UTC(), true
	}
	start, hasStart := timeOf("StartTime")
	end, hasEnd := timeOf("EndTime")
	size := 50
	if value, ok := fields["MaxResults"].(float64); ok && value > 0 {
		size = int(value)
	}
	offset := 0
	if token, ok := fields["NextToken"].(string); ok {
		offset, _ = strconv.Atoi(token)
	}
	n.mu.Lock()
	n.calls["LookupEvents/"+region]++
	now := n.clock()
	var matching []busyEvent
	if region == n.region {
		for _, event := range n.events {
			if event.delivered.After(now) || hasStart && event.at.Before(start) || hasEnd && !event.at.Before(end) {
				continue
			}
			matching = append(matching, event)
		}
	}
	n.mu.Unlock()
	sort.SliceStable(matching, func(left, right int) bool { return matching[left].at.After(matching[right].at) })
	page := []any{}
	for index := offset; index < len(matching) && index < offset+size; index++ {
		event := matching[index]
		document := map[string]any{"eventVersion": "1.10", "eventName": event.name, "eventSource": event.source, "readOnly": false,
			"awsRegion": n.region, "eventID": event.id, "eventTime": event.at.Format(time.RFC3339),
			"userIdentity": map[string]any{"type": "AssumedRole", "arn": event.principal, "accountId": n.account},
			"userAgent":    event.userAgent, "requestParameters": event.request, "responseElements": event.response}
		if event.errorCode != "" {
			document["errorCode"] = event.errorCode
			document["errorMessage"] = "Request would have succeeded, but DryRun flag is set."
		}
		encoded, _ := json.Marshal(document)
		resources := []any{}
		for _, name := range event.resources {
			resources = append(resources, map[string]any{"ResourceName": name})
		}
		page = append(page, map[string]any{"EventId": event.id, "EventName": event.name, "EventSource": event.source,
			"EventTime": event.at.Unix(), "ReadOnly": "false", "Resources": resources, "CloudTrailEvent": string(encoded)})
	}
	answer := map[string]any{"Events": page}
	if offset+size < len(matching) {
		answer["NextToken"] = strconv.Itoa(offset + size)
	}
	encoded, _ := json.Marshal(answer)
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"application/x-amz-json-1.1"}}, Body: io.NopCloser(bytes.NewReader(encoded)),
		ContentLength: int64(len(encoded)), Request: request}
}

// busyReplica is one replica's collector (and scheduler, when it runs one)
// on its own Postgres provider over the shared database, reading the
// shared busy network through its own view.
type busyReplica struct {
	provider  storage.Provider
	store     *snapshot.Store
	ledger    storage.AWSCallCountStore
	collector *collect.Collector
	scheduler *collect.Scheduler
	target    collect.Target

	mu    sync.Mutex
	ranAt map[string][]time.Time
}

func newBusyReplica(t *testing.T, dsn string, clock *dayClock, transport http.RoundTripper, account, region string, scheduled bool, options ...collect.Option) *busyReplica {
	t.Helper()
	provider, err := storage.NewPostgres(storage.PostgresOptions{DSN: dsn})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = provider.Close() })
	ledger, ok := storage.AWSCallCountsOf(provider)
	if !ok {
		t.Fatal("the Postgres provider keeps no call ledger")
	}
	r := &busyReplica{provider: provider, ledger: ledger, ranAt: map[string][]time.Time{}}
	scope := tenancy.DefaultOrgScope()
	r.store = snapshot.New(provider, scope, snapshot.WithClock(clock.Now))
	limiter := limit.NewManager(1000)
	limiter.Lane(limit.CloudTrailLane, 1000)
	r.collector = collect.New(r.store, limiter, append([]collect.Option{collect.WithHTTPClient(&http.Client{Transport: transport}), collect.WithClock(clock.Now),
		collect.WithSleep(func(context.Context, time.Duration) error { return nil }),
		collect.WithCallLedger(func(ctx context.Context, counts []storage.AWSCallCount) error {
			r.mu.Lock()
			for _, count := range counts {
				for range count.Runs {
					r.ranAt[count.Region+"/"+count.Source] = append(r.ranAt[count.Region+"/"+count.Source], clock.Now())
				}
			}
			r.mu.Unlock()
			return ledger.AddAWSCallCounts(ctx, scope, counts)
		})}, options...)...)
	r.target = collect.Target{AccountID: account, Regions: []string{region},
		Credentials: credentials.NewStaticCredentialsProvider("AKIDBUSYNET", "busy-net-secret", "session-"+account)}
	if scheduled {
		r.scheduler = collect.NewScheduler(r.collector, func(context.Context) []collect.Target { return []collect.Target{r.target} },
			func() collect.Intervals { return collect.Intervals{} }, nil, collect.WithSchedulerClock(clock.Now),
			collect.WithCallTarget(func() int { return 20000 }, func(ctx context.Context, since time.Time) (map[string]int64, error) {
				return callcost.SteadyTotals(ctx, ledger, scope, since.Add(24*time.Hour))
			}),
			// As the server wires it: the ledger's record of the window (where
			// it starts, every replica's and earlier process's re-reads).
			collect.WithCallHistory(func(ctx context.Context, since time.Time) (map[string]collect.CallHistory, error) {
				return callcost.History(ctx, ledger, scope, since.Add(24*time.Hour))
			}))
	}
	return r
}

func (r *busyReplica) runs(unit string, from, to time.Time) []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []time.Time
	for _, at := range r.ranAt[unit] {
		if !at.Before(from) && at.Before(to) {
			out = append(out, at)
		}
	}
	return out
}

func (r *busyReplica) unitRuns(from, to time.Time) map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[string]int{}
	for unit, times := range r.ranAt {
		for _, at := range times {
			if !at.Before(from) && at.Before(to) {
				out[unit]++
			}
		}
	}
	return out
}

// vpc is the stored network generation: resources by ARN.
func (r *busyReplica) vpc(t *testing.T, account, region string) (map[string]model.Resource, uint64) {
	t.Helper()
	generation, _, ok, err := r.store.Current(context.Background(), model.Unit{Account: account, Region: region, Service: "vpc"})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil, 0
	}
	out := make(map[string]model.Resource, len(generation.Resources))
	for _, resource := range generation.Resources {
		out[resource.ARN] = resource
	}
	return out, generation.Seq
}

// openPorts are the ports a stored security group opens to 0.0.0.0/0.
func openPorts(resource model.Resource) []int {
	rules, _ := model.DecodePortRules(resource.Attributes[model.AttrIngress])
	var out []int
	for _, rule := range rules {
		if !rule.Egress && !rule.Deny && rule.CIDR == "0.0.0.0/0" {
			for port := rule.FromPort; port <= rule.ToPort && port-rule.FromPort < 100; port++ {
				out = append(out, port)
			}
		}
	}
	sort.Ints(out)
	return out
}

func hasPort(ports []int, port int) bool {
	for _, got := range ports {
		if got == port {
			return true
		}
	}
	return false
}

func busyDir(t *testing.T, dir string) (dsn string, out *results) {
	t.Helper()
	dsn, root := os.Getenv("TEST_POSTGRES_DSN"), os.Getenv("AWS_REPLICAS_DIR")
	if dsn == "" || root == "" {
		t.Skip("needs TEST_POSTGRES_DSN and AWS_REPLICAS_DIR")
	}
	root = filepath.Join(root, dir+"-oss")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	return dsn, &results{path: filepath.Join(root, dir+"-verdict.json"), data: map[string]any{}}
}

func clockTimes(times []time.Time) []string {
	out := make([]string, 0, len(times))
	for _, at := range times {
		out = append(out, at.Format("15:04:05"))
	}
	return out
}

// TestAWSNamedRereadRacesWholeReadOnPostgres runs two replicas on one
// Postgres database. Replica A's scheduler re-reads one named security
// group after a change; while A's read is in flight, the group changes
// again (and another group and an interface are deleted) and replica B
// reads and commits the whole network. A's commit, built on the
// generation it read, must not land over B's: B's newer record of the
// group survives, nothing B found deleted comes back, and A reads the
// group it held again on its next poll. A second race deletes the named
// group itself while A reads it: it stays deleted.
func TestAWSNamedRereadRacesWholeReadOnPostgres(t *testing.T) {
	dsn, out := busyDir(t, "named-reread-race")
	fake, err := fakeaws.NewServer(fakeaws.ScenarioBadDeploy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(fake.Close)
	const account, region = "111122223333", "us-east-1"
	clock := &dayClock{now: time.Now().UTC().Truncate(time.Hour)}
	fake.SetClock(clock.Now)
	net := newBusyNet(account, region, clock.Now, fake.HTTPClient().Transport)
	raced, doomed, gone := busyServiceGroup(1), busyServiceGroup(2), busyServiceGroup(3)
	net.mutate(func(n *busyNet) {
		n.interfaces["eni-0b05e000000000dea"] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{gone}}
		n.interfaces["eni-0b05e000000000cee"] = &busyInterface{subnet: busyPrivateSubnet, groups: []string{raced}}
	})
	a := newBusyReplica(t, dsn, clock, busyView{net: net, hooks: true}, account, region, true)
	b := newBusyReplica(t, dsn, clock, busyView{net: net}, account, region, false)
	tick := func(duration time.Duration, sample func()) {
		for end := clock.Now().Add(duration); clock.Now().Before(end); clock.Advance(10 * time.Second) {
			a.scheduler.RunDue(context.Background())
			if sample != nil {
				sample()
			}
		}
	}
	tick(90*time.Minute, nil) // the first read, its catch-up, nothing changing
	var problems []string
	stored, settledSeq := a.vpc(t, account, region)
	if stored == nil {
		t.Fatal("replica A stored no network after its first read")
	}
	for _, id := range []string{raced, doomed, gone} {
		if _, ok := stored[net.arn("security-group", id)]; !ok {
			problems = append(problems, "the first read did not store "+id)
		}
	}

	// Race 1: a named re-read of raced against B's whole read that finds
	// raced changed again and gone deleted.
	var bSeq uint64
	var bErr error
	raceAt := time.Time{}
	net.mutate(func(n *busyNet) {
		n.groups[raced][5432] = true
		n.hook = busyHook{
			match: func(action string, values url.Values) bool {
				ids := filterValues(values, "group-id")
				return action == "DescribeSecurityGroups" && len(ids) > 0 && ids[0] == raced
			},
			run: func() {
				net.mutate(func(n *busyNet) {
					n.groups[raced][6379] = true
					delete(n.groups, gone)
					delete(n.interfaces, "eni-0b05e000000000dea")
				})
				raceAt = clock.Now()
				_, bErr = b.collector.Sync(context.Background(), b.target, collect.KindInventory)
				_, bSeq = b.vpc(t, account, region)
			},
		}
	})
	changeAt := clock.Now()
	net.deliver(busyEvent{name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com",
		request: map[string]any{"groupId": raced, "ipPermissions": map[string]any{"items": []any{map[string]any{"ipProtocol": "tcp", "fromPort": 5432, "toPort": 5432}}}}})
	var resurrected []string
	sawRaced := map[string]bool{}
	sample := func() {
		if raceAt.IsZero() {
			return
		}
		now, _ := a.vpc(t, account, region)
		if _, ok := now[net.arn("security-group", gone)]; ok {
			resurrected = append(resurrected, clock.Now().Format("15:04:05")+" "+gone)
		}
		if _, ok := now[net.arn("network-interface", "eni-0b05e000000000dea")]; ok {
			resurrected = append(resurrected, clock.Now().Format("15:04:05")+" eni-0b05e000000000dea")
		}
		if group, ok := now[net.arn("security-group", raced)]; ok {
			sawRaced[fmt.Sprint(openPorts(group))] = true
		}
	}
	tick(7*time.Minute, sample)
	if raceAt.IsZero() {
		problems = append(problems, "race 1: replica A never re-read "+raced+" by name after its change")
	}
	if bErr != nil {
		problems = append(problems, "race 1: replica B's whole read failed: "+bErr.Error())
	}
	afterRace, afterSeq := a.vpc(t, account, region)
	racedPorts := openPorts(afterRace[net.arn("security-group", raced)])
	if !hasPort(racedPorts, 6379) || !hasPort(racedPorts, 5432) {
		problems = append(problems, fmt.Sprintf("race 1: %s stored with ports %v after the race; want B's newer record (5432 and 6379)", raced, racedPorts))
	}
	tick(8*time.Minute, sample) // the next poll
	heldReads := net.groupReadsNaming(raced, raceAt.Add(time.Second))
	if len(heldReads) == 0 || heldReads[0].Sub(raceAt) > 6*time.Minute {
		problems = append(problems, fmt.Sprintf("race 1: the held group %s was not read again on the next poll (reads after the race at %s: %v)",
			raced, raceAt.Format("15:04:05"), clockTimes(heldReads)))
	}

	// Race 2: the named group itself is deleted while A reads it.
	race2At := time.Time{}
	var b2Err error
	net.mutate(func(n *busyNet) {
		n.groups[doomed][3306] = true
		n.hook = busyHook{
			match: func(action string, values url.Values) bool {
				ids := filterValues(values, "group-id")
				return action == "DescribeSecurityGroups" && len(ids) > 0 && ids[0] == doomed
			},
			run: func() {
				net.mutate(func(n *busyNet) { delete(n.groups, doomed) })
				race2At = clock.Now()
				_, b2Err = b.collector.Sync(context.Background(), b.target, collect.KindInventory)
			},
		}
	})
	net.deliver(busyEvent{name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com",
		request: map[string]any{"groupId": doomed, "ipPermissions": map[string]any{"items": []any{map[string]any{"ipProtocol": "tcp", "fromPort": 3306, "toPort": 3306}}}}})
	var doomedBack []string
	tick(30*time.Minute, func() {
		sample()
		if race2At.IsZero() {
			return
		}
		now, _ := a.vpc(t, account, region)
		if _, ok := now[net.arn("security-group", doomed)]; ok {
			doomedBack = append(doomedBack, clock.Now().Format("15:04:05"))
		}
	})
	if race2At.IsZero() {
		problems = append(problems, "race 2: replica A never re-read "+doomed+" by name after its change")
	}
	if b2Err != nil {
		problems = append(problems, "race 2: replica B's whole read failed: "+b2Err.Error())
	}
	if len(doomedBack) > 0 {
		problems = append(problems, fmt.Sprintf("race 2: the deleted group %s was stored again at %d samples (first %s)", doomed, len(doomedBack), doomedBack[0]))
	}
	doomedReads := net.groupReadsNaming(doomed, race2At.Add(time.Second))
	if !race2At.IsZero() && (len(doomedReads) == 0 || doomedReads[0].Sub(race2At) > 6*time.Minute) {
		problems = append(problems, fmt.Sprintf("race 2: the held group %s was not read again on the next poll (reads: %v)", doomed, clockTimes(doomedReads)))
	}
	if len(resurrected) > 0 {
		problems = append(problems, fmt.Sprintf("a resource replica B found deleted was stored again at %d samples (first %s)", len(resurrected), resurrected[0]))
	}
	final, finalSeq := a.vpc(t, account, region)
	finalPorts := openPorts(final[net.arn("security-group", raced)])
	if !hasPort(finalPorts, 6379) {
		problems = append(problems, fmt.Sprintf("at the end %s is stored with ports %v; want 5432 and 6379", raced, finalPorts))
	}
	seen := sortedKeys(sawRaced)
	for _, ports := range seen {
		if !strings.Contains(ports, "6379") {
			problems = append(problems, fmt.Sprintf("after the race %s was stored with ports %s: replica A's older record landed over B's", raced, ports))
		}
	}
	out.put("named_reread_race", map[string]any{
		"change_at": changeAt.Format("15:04:05"), "race_1_at": raceAt.Format("15:04:05"), "race_2_at": race2At.Format("15:04:05"),
		"seq_settled": settledSeq, "seq_b_whole_read": bSeq, "seq_after_race": afterSeq, "seq_final": finalSeq,
		"raced_ports_after_race": racedPorts, "raced_ports_seen": seen, "held_rereads_of_raced": clockTimes(heldReads),
		"held_rereads_of_doomed": clockTimes(doomedReads), "doomed_back_samples": len(doomedBack), "resurrected_samples": len(resurrected),
		"calls": net.take(), "problems": problems})
	for _, problem := range problems {
		t.Error(problem)
	}
}
