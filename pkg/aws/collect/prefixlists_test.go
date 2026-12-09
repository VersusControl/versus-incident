package collect

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VersusControl/versus-incident/pkg/aws/limit"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
	"github.com/VersusControl/versus-incident/pkg/aws/snapshot"
)

// prefixListAWS answers the two prefix list reads in code: pl-0c000001 (the
// customer's, holding 0.0.0.0/0), pl-0a000001 (the customer's, a private
// range), pl-0b000001 (the customer's, its entries refused) and pl-0d000001
// (AWS-managed); a describe naming any other list fails as EC2's does for
// a deleted one, and a filter on the IDs leaves it out. It counts the entry reads per list.
type prefixListAWS struct {
	mu        sync.Mutex
	entries   map[string]int
	describes int
}

func (fake *prefixListAWS) Do(request *http.Request) (*http.Response, error) {
	body, _ := io.ReadAll(request.Body)
	request.Body = io.NopCloser(bytes.NewReader(body))
	form, _ := url.ParseQuery(string(body))
	reply := func(status int, xml string) (*http.Response, error) {
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"text/xml;charset=UTF-8"}}, ContentLength: int64(len(xml)),
			Body: io.NopCloser(strings.NewReader(xml)), Request: request}, nil
	}
	const namespace = ` xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"`
	switch form.Get("Action") {
	case "DescribeManagedPrefixLists":
		fake.mu.Lock()
		fake.describes++
		fake.mu.Unlock()
		owners := map[string]string{"pl-0c000001": productionAccount, "pl-0a000001": productionAccount, "pl-0b000001": productionAccount, "pl-0d000001": "AWS"}
		items := ""
		byFilter := form.Get("Filter.1.Name") == "prefix-list-id"
		for key, values := range form {
			if !strings.HasPrefix(key, "PrefixListId.") && !(byFilter && strings.HasPrefix(key, "Filter.1.Value.")) {
				continue
			}
			id := values[0]
			if _, known := owners[id]; !known && byFilter {
				// A filter leaves a list AWS does not know out.
				continue
			} else if !known {
				// A list AWS does not know fails the whole call.
				return reply(http.StatusBadRequest, `<Response><Errors><Error><Code>InvalidPrefixListID.NotFound</Code><Message>The prefix list ID '`+id+
					`' does not exist</Message></Error></Errors><RequestID>r</RequestID></Response>`)
			}
			items += "<item><prefixListId>" + id + "</prefixListId><prefixListName>" + id + "-name</prefixListName><ownerId>" + owners[id] +
				"</ownerId><state>create-complete</state></item>"
		}
		return reply(http.StatusOK, `<DescribeManagedPrefixListsResponse`+namespace+`><requestId>r</requestId><prefixListSet>`+items+`</prefixListSet></DescribeManagedPrefixListsResponse>`)
	case "GetManagedPrefixListEntries":
		id := form.Get("PrefixListId")
		fake.mu.Lock()
		fake.entries[id]++
		fake.mu.Unlock()
		if id == "pl-0b000001" {
			return reply(http.StatusForbidden, `<Response><Errors><Error><Code>UnauthorizedOperation</Code><Message>not authorized</Message></Error></Errors><RequestID>r</RequestID></Response>`)
		}
		cidrs := map[string][]string{"pl-0c000001": {"10.0.0.0/8", "0.0.0.0/0"}, "pl-0a000001": {"10.0.0.0/8", "192.168.0.0/16"}}[id]
		items := ""
		for _, cidr := range cidrs {
			items += "<item><cidr>" + cidr + "</cidr></item>"
		}
		return reply(http.StatusOK, `<GetManagedPrefixListEntriesResponse`+namespace+`><requestId>r</requestId><entrySet>`+items+`</entrySet></GetManagedPrefixListEntriesResponse>`)
	}
	return reply(http.StatusBadRequest, `<Response><Errors><Error><Code>InvalidAction</Code></Error></Errors></Response>`)
}

// The VPC unit reads every prefix list its security groups refer to: who
// manages it, and, for the customer's own lists, whether the entries hold
// the whole internet, one entry read per list however many groups name it.
// AWS-managed lists are not read further. A refused entry read leaves the
// list not read, with a denied gap naming the call.
func TestPrefixListsAreReadOncePerListAndJudgedForTheWorld(t *testing.T) {
	fake := &prefixListAWS{entries: map[string]int{}}
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	c := &call{env: env{account: productionAccount, region: testRegion, credentials: testCredentials(productionAccount),
		httpClient: fake, limiter: limit.NewManager(1000), sleep: noSleep},
		unit: unit, partition: "aws", endpointRegion: testRegion, now: time.Now()}
	api, err := ec2Client(c)
	if err != nil {
		t.Fatal(err)
	}
	group := func(id string, lists ...string) model.Resource {
		var rules []model.PortRule
		for _, list := range lists {
			rules = append(rules, model.PortRule{Protocol: "tcp", FromPort: 22, ToPort: 22, PrefixList: list})
		}
		return model.Resource{Type: "security-group", Attributes: map[string]string{model.AttrIngress: model.EncodePortRules(rules)}}
	}
	ids := referencedPrefixLists([]model.Resource{group("sg-a", "pl-0c000001", "pl-0d000001"), group("sg-b", "pl-0c000001", "pl-0a000001", "pl-0b000001")})
	if strings.Join(ids, ",") != "pl-0a000001,pl-0b000001,pl-0c000001,pl-0d000001" {
		t.Fatalf("referenced lists = %v", ids)
	}
	read := c.readPrefixLists(context.Background(), api, ids)

	byID := map[string]model.Resource{}
	for _, resource := range read.resources {
		byID[resource.Attributes[model.AttrID]] = resource
		if resource.Type != "prefix-list" || resource.ARN != c.ec2ARN("prefix-list", resource.Attributes[model.AttrID]) {
			t.Fatalf("prefix list record = %+v", resource)
		}
	}
	for id, want := range map[string]struct{ managedBy, openTo, notRead string }{
		"pl-0c000001": {"customer", "0.0.0.0/0", ""},
		"pl-0a000001": {"customer", "none", ""},
		"pl-0b000001": {"customer", "", "GetManagedPrefixListEntries"},
		"pl-0d000001": {"aws", "", ""},
	} {
		got := byID[id].Attributes
		if got[model.AttrManagedBy] != want.managedBy || got[model.AttrOpenTo] != want.openTo || got[model.AttrNotRead] != want.notRead {
			t.Errorf("%s = %v, want managed by %q, open to %q, not read %q", id, got, want.managedBy, want.openTo, want.notRead)
		}
	}
	for id, want := range map[string]int{"pl-0c000001": 1, "pl-0a000001": 1, "pl-0b000001": 1, "pl-0d000001": 0} {
		if fake.entries[id] != want {
			t.Errorf("%s entries read %d times, want %d", id, fake.entries[id], want)
		}
	}
	if read.describeErr != nil || len(read.entryErrs) != 1 || errorCode(read.entryErrs[0]) != CodeDenied {
		t.Fatalf("failed reads = %v, %v; want one denied entry read", read.describeErr, read.entryErrs)
	}
}

// A prefix list named on its own, as a held record or a change to the list
// names it, is re-read by ID with its entries, and the answer is the whole
// truth for it.
func TestNamedPrefixListIsReReadByID(t *testing.T) {
	fake := &prefixListAWS{entries: map[string]int{}}
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	c := &call{env: env{account: productionAccount, region: testRegion, credentials: testCredentials(productionAccount),
		httpClient: fake, limiter: limit.NewManager(1000), sleep: noSleep},
		unit: unit, partition: "aws", endpointRegion: testRegion, now: time.Now()}
	list := c.ec2ARN("prefix-list", "pl-0c000001")
	if !fetchable(list, unit) {
		t.Fatalf("%s is not fetchable by ID by the network read", list)
	}
	fresh, asked, err := readNetworkNamed(context.Background(), c, []string{list}, snapshot.Generation{})
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.resources) != 1 || fresh.resources[0].ARN != list || fresh.resources[0].Attributes[model.AttrOpenTo] != "0.0.0.0/0" || !asked[list] {
		t.Fatalf("named re-read of %s = %+v, asked %v; want the list, open to the world", list, fresh.resources, asked)
	}
	if fake.entries["pl-0c000001"] != 1 {
		t.Fatalf("the list's entries were read %d times; want once", fake.entries["pl-0c000001"])
	}
}

// A named re-read of a deleted prefix list and a live one, in one poll, is
// one list filtered by their IDs: the deleted one is not in the answer and
// is dropped from the stored unit, and the live one's entries are read. A
// list of IDs would have failed on the deleted one and been asked again.
func TestNamedReReadDropsADeletedPrefixList(t *testing.T) {
	fake := &prefixListAWS{entries: map[string]int{}}
	unit := model.Unit{Account: productionAccount, Region: testRegion, Service: "vpc"}
	c := &call{env: env{account: productionAccount, region: testRegion, credentials: testCredentials(productionAccount),
		httpClient: fake, limiter: limit.NewManager(1000), sleep: noSleep},
		unit: unit, partition: "aws", endpointRegion: testRegion, now: time.Now()}
	gone, open := c.ec2ARN("prefix-list", "pl-0e000001"), c.ec2ARN("prefix-list", "pl-0c000001")
	fresh, asked, err := readNetworkNamed(context.Background(), c, []string{gone, open}, snapshot.Generation{})
	if err != nil {
		t.Fatal(err)
	}
	if len(fresh.gaps) != 0 {
		t.Fatalf("the re-read left gaps %+v; a deleted list is an answer, not a failed read", fresh.gaps)
	}
	if fake.describes != 1 {
		t.Fatalf("the re-read described prefix lists %d times; want one filtered call", fake.describes)
	}
	stored := snapshot.Generation{Resources: []model.Resource{
		{ARN: gone, Type: "prefix-list", Attributes: map[string]string{model.AttrID: "pl-0e000001"}},
		{ARN: open, Type: "prefix-list", Attributes: map[string]string{model.AttrID: "pl-0c000001", model.AttrOpenTo: "none"}}}}
	merged := mergeNamed(stored, fresh, asked)
	held := map[string]model.Resource{}
	for _, resource := range merged.resources {
		held[resource.ARN] = resource
	}
	if _, ok := held[gone]; ok {
		t.Errorf("the deleted list %s is still in the unit", gone)
	}
	if held[open].Attributes[model.AttrOpenTo] != "0.0.0.0/0" || fake.entries["pl-0c000001"] != 1 {
		t.Errorf("the live list reads %v after %d entry reads; want its entries read once, open to the world", held[open].Attributes, fake.entries["pl-0c000001"])
	}
}
