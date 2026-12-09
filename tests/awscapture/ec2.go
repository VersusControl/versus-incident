package awscapture

import (
	"encoding/json"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
)

// ec2Reads are the EC2 reads the capture answers, with the inventory file
// each reads and the output it fills.
var ec2Reads = map[string]struct {
	file   string
	output func() any
}{
	"DescribeVpcs":               {"ec2-describe-vpcs.json", func() any { return &ec2.DescribeVpcsOutput{} }},
	"DescribeSubnets":            {"ec2-describe-subnets.json", func() any { return &ec2.DescribeSubnetsOutput{} }},
	"DescribeRouteTables":        {"ec2-describe-route-tables.json", func() any { return &ec2.DescribeRouteTablesOutput{} }},
	"DescribeInternetGateways":   {"ec2-describe-internet-gateways.json", func() any { return &ec2.DescribeInternetGatewaysOutput{} }},
	"DescribeNatGateways":        {"ec2-describe-nat-gateways.json", func() any { return &ec2.DescribeNatGatewaysOutput{} }},
	"DescribeSecurityGroups":     {"ec2-describe-security-groups.json", func() any { return &ec2.DescribeSecurityGroupsOutput{} }},
	"DescribeManagedPrefixLists": {"ec2-describe-managed-prefix-lists.json", func() any { return &ec2.DescribeManagedPrefixListsOutput{} }},
	"DescribeNetworkInterfaces":  {"ec2-describe-network-interfaces.json", func() any { return &ec2.DescribeNetworkInterfacesOutput{} }},
	"DescribeVpcEndpoints":       {"ec2-describe-vpc-endpoints.json", func() any { return &ec2.DescribeVpcEndpointsOutput{} }},
	"DescribeNetworkAcls":        {"ec2-describe-network-acls.json", func() any { return &ec2.DescribeNetworkAclsOutput{} }},
	"DescribeInstances":          {"ec2-describe-instances.json", func() any { return &ec2.DescribeInstancesOutput{} }},
	"DescribeAddresses":          {"ec2-describe-addresses.json", func() any { return &ec2.DescribeAddressesOutput{} }},
}

// EC2 answers one EC2 request of a Region from the captured inventory. An
// action the capture does not hold is answered empty.
func (capture *Capture) EC2(request *http.Request, region string, values url.Values) *http.Response {
	action := values.Get("Action")
	read, ok := ec2Reads[action]
	if action == "GetManagedPrefixListEntries" {
		return capture.prefixListEntries(request, region, values)
	}
	if !ok {
		capture.count(region + "/" + action)
		return ec2Answer(request, action, "")
	}
	output := read.output()
	capture.mu.Lock()
	data := capture.inventory[region][read.file]
	capture.mu.Unlock()
	if len(data) > 0 {
		if err := json.Unmarshal(data, output); err != nil {
			return ec2Error(request, "InternalError", fmt.Sprintf("capture %s/%s: %v", region, read.file, err))
		}
	}
	key := region + "/" + action
	var refused *http.Response
	switch out := output.(type) {
	case *ec2.DescribeNetworkInterfacesOutput:
		out.NetworkInterfaces, key, refused = capture.interfaces(request, region, values, out.NetworkInterfaces, key)
	case *ec2.DescribeSecurityGroupsOutput:
		ids, byFilter := listValues(values, "GroupId"), filterValues(values, "group-id")
		if len(ids)+len(byFilter) > 0 {
			key += "/filtered"
		}
		for _, id := range ids {
			if !shaped(id, "sg") {
				refused = ec2Error(request, "InvalidGroupId.Malformed", "Invalid id: \""+id+"\"")
			}
		}
		out.SecurityGroups = keep(out.SecurityGroups, append(ids, byFilter...), func(group ec2types.SecurityGroup) string { return deref(group.GroupId) })
	case *ec2.DescribeRouteTablesOutput:
		byFilter := filterValues(values, "route-table-id")
		if len(byFilter) > 0 {
			key += "/filtered"
		}
		out.RouteTables = keep(out.RouteTables, byFilter, func(table ec2types.RouteTable) string { return deref(table.RouteTableId) })
	case *ec2.DescribeNetworkAclsOutput:
		byFilter := append(listValues(values, "NetworkAclId"), filterValues(values, "network-acl-id")...)
		if len(byFilter) > 0 {
			key += "/filtered"
		}
		out.NetworkAcls = keep(out.NetworkAcls, byFilter, func(acl ec2types.NetworkAcl) string { return deref(acl.NetworkAclId) })
	case *ec2.DescribeManagedPrefixListsOutput:
		ids := append(listValues(values, "PrefixListId"), filterValues(values, "prefix-list-id")...)
		if len(ids) > 0 {
			key += "/filtered"
		}
		out.PrefixLists = keep(out.PrefixLists, ids, func(list ec2types.ManagedPrefixList) string { return deref(list.PrefixListId) })
	case *ec2.DescribeInstancesOutput:
		ids := listValues(values, "InstanceId")
		for _, id := range ids {
			if !shaped(id, "i") {
				refused = ec2Error(request, "InvalidInstanceID.Malformed", "Invalid id: \""+id+"\"")
			}
		}
		if len(ids) > 0 {
			key += "/ids"
			wanted := set(ids)
			var reservations []ec2types.Reservation
			for _, reservation := range out.Reservations {
				reservation.Instances = keep(reservation.Instances, nil, nil)
				for _, instance := range reservation.Instances {
					if wanted[deref(instance.InstanceId)] {
						reservation.Instances = append(reservation.Instances, instance)
					}
				}
				if len(reservation.Instances) > 0 {
					reservations = append(reservations, reservation)
				}
			}
			out.Reservations = reservations
		}
	}
	capture.count(key)
	if refused != nil {
		return refused
	}
	paginate(output, values)
	return ec2Answer(request, action, encodeFields(reflect.ValueOf(output).Elem()))
}

// interfaces filters the captured interfaces as EC2 does: by ID (an unknown
// one fails the call, naming one), by the network-interface-id filter (an
// unknown one is left out of the answer), or by attached instance. Any ID
// that is not an interface ID fails the call as malformed.
func (capture *Capture) interfaces(request *http.Request, region string, values url.Values, all []ec2types.NetworkInterface, key string) ([]ec2types.NetworkInterface, string, *http.Response) {
	ids, byFilter, instances := listValues(values, "NetworkInterfaceId"), filterValues(values, "network-interface-id"), filterValues(values, "attachment.instance-id")
	read := InterfaceRead{Region: region}
	switch {
	case len(ids) > 0:
		key += "/ids"
		read.Filter, read.IDs = "ids", ids
	case len(byFilter) > 0:
		key += "/filtered"
		read.Filter, read.IDs = "network-interface-id", byFilter
	case len(instances) > 0:
		key += "/instances"
		read.Filter, read.IDs = "attachment.instance-id", instances
	default:
		return all, key, nil
	}
	defer func() {
		capture.mu.Lock()
		capture.reads = append(capture.reads, read)
		capture.mu.Unlock()
	}()
	for _, id := range append(append([]string(nil), ids...), byFilter...) {
		if !shaped(id, "eni") {
			read.Error = "InvalidNetworkInterfaceId.Malformed"
			return nil, key, ec2Error(request, read.Error, "Invalid id: \""+id+"\" (expecting \"eni-...\")")
		}
	}
	known := map[string]bool{}
	for _, item := range all {
		known[deref(item.NetworkInterfaceId)] = true
	}
	for _, id := range ids {
		if !known[id] {
			read.Error = "InvalidNetworkInterfaceID.NotFound"
			return nil, key, ec2Error(request, read.Error, "The networkInterface ID '"+id+"' does not exist")
		}
	}
	if len(instances) > 0 {
		wanted := set(instances)
		var out []ec2types.NetworkInterface
		for _, item := range all {
			if item.Attachment != nil && wanted[deref(item.Attachment.InstanceId)] {
				out = append(out, item)
			}
		}
		return out, key, nil
	}
	return keep(all, append(ids, byFilter...), func(item ec2types.NetworkInterface) string { return deref(item.NetworkInterfaceId) }), key, nil
}

func (capture *Capture) prefixListEntries(request *http.Request, region string, values url.Values) *http.Response {
	id := values.Get("PrefixListId")
	capture.count(region + "/GetManagedPrefixListEntries")
	capture.mu.Lock()
	data, ok := capture.inventory[region]["prefix-list-entries/"+id+".json"]
	capture.mu.Unlock()
	if !ok {
		return ec2Error(request, "InvalidPrefixListID.NotFound", "The prefix list ID '"+id+"' does not exist")
	}
	output := &ec2.GetManagedPrefixListEntriesOutput{}
	if err := json.Unmarshal(data, output); err != nil {
		return ec2Error(request, "InternalError", err.Error())
	}
	return ec2Answer(request, "GetManagedPrefixListEntries", encodeFields(reflect.ValueOf(output).Elem()))
}

// keep is items whose ID is in ids, or all of them when ids is empty.
func keep[T any](items []T, ids []string, id func(T) string) []T {
	if id == nil {
		return items[:0:0]
	}
	if len(ids) == 0 {
		return items
	}
	wanted := set(ids)
	var out []T
	for _, item := range items {
		if wanted[id(item)] {
			out = append(out, item)
		}
	}
	return out
}

// paginate cuts the output's one list to the page MaxResults and NextToken
// ask for, and sets the next token.
func paginate(output any, values url.Values) {
	size, _ := strconv.Atoi(values.Get("MaxResults"))
	if size <= 0 {
		return
	}
	offset, _ := strconv.Atoi(values.Get("NextToken"))
	value := reflect.ValueOf(output).Elem()
	for index := range value.NumField() {
		field := value.Field(index)
		if field.Kind() != reflect.Slice || !value.Type().Field(index).IsExported() {
			continue
		}
		total := field.Len()
		from, to := min(offset, total), min(offset+size, total)
		field.Set(field.Slice(from, to))
		if next := value.FieldByName("NextToken"); next.IsValid() && to < total {
			token := strconv.Itoa(to)
			next.Set(reflect.ValueOf(&token))
		}
		return
	}
}

// encodeFields writes a struct's fields as EC2's XML: element names from
// ec2Names, else the field name; lists as items.
func encodeFields(value reflect.Value) string {
	var out strings.Builder
	typ := value.Type()
	for index := range value.NumField() {
		field := typ.Field(index)
		if !field.IsExported() || field.Name == "ResultMetadata" {
			continue
		}
		name := ec2Names[typ.Name()][field.Name]
		if name == "" {
			runes := []rune(field.Name)
			runes[0] = unicode.ToLower(runes[0])
			name = string(runes)
		}
		inner, ok := encodeValue(value.Field(index))
		if ok {
			out.WriteString("<" + name + ">" + inner + "</" + name + ">")
		}
	}
	return out.String()
}

var timeType = reflect.TypeOf(time.Time{})

func encodeValue(value reflect.Value) (string, bool) {
	switch value.Kind() {
	case reflect.Pointer, reflect.Interface:
		if value.IsNil() {
			return "", false
		}
		return encodeValue(value.Elem())
	case reflect.Slice:
		if value.Len() == 0 {
			return "", false
		}
		var out strings.Builder
		for index := range value.Len() {
			inner, _ := encodeValue(value.Index(index))
			out.WriteString("<item>" + inner + "</item>")
		}
		return out.String(), true
	case reflect.Struct:
		if value.Type() == timeType {
			return value.Interface().(time.Time).UTC().Format("2006-01-02T15:04:05.000Z"), true
		}
		return encodeFields(value), true
	case reflect.String:
		if value.String() == "" {
			return "", false
		}
		return html.EscapeString(value.String()), true
	case reflect.Bool:
		return strconv.FormatBool(value.Bool()), true
	case reflect.Int, reflect.Int32, reflect.Int64:
		return strconv.FormatInt(value.Int(), 10), true
	case reflect.Float32, reflect.Float64:
		return strconv.FormatFloat(value.Float(), 'f', -1, 64), true
	}
	return "", false
}

// shaped reports an EC2 ID of the shape AWS issues for its prefix.
func shaped(id, prefix string) bool {
	rest, ok := strings.CutPrefix(id, prefix+"-")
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

func set(values []string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[value] = true
	}
	return out
}

func deref(value *string) string {
	if value == nil {
		return ""
	}
	return *value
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

func ec2Answer(request *http.Request, action, inner string) *http.Response {
	body := `<` + action + `Response xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>capture</requestId>` + inner + `</` + action + `Response>`
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)), Request: request}
}

func ec2Error(request *http.Request, code, message string) *http.Response {
	body := `<Response><Errors><Error><Code>` + code + `</Code><Message>` + html.EscapeString(message) + `</Message></Error></Errors><RequestID>capture</RequestID></Response>`
	return &http.Response{StatusCode: http.StatusBadRequest, Status: "400 Bad Request", Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": []string{"text/xml"}}, Body: io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)), Request: request}
}
