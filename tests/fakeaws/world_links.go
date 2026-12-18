package fakeaws

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
)

// The world answers the link reads of a single standalone account: no
// transit gateway, no shares, no hosted zone (unless EnvHostedZones asks), no key or repository, no
// bucket policy, and no organization. Each is the empty answer AWS gives,
// so a world sync stays clean while the link units run.

func init() {
	for operation, handler := range map[string]worldHandler{
		"ec2:DescribeTransitGateways":           (*Server).worldTransitGateways,
		"ec2:DescribeTransitGatewayAttachments": (*Server).worldTransitGatewayAttachments,
		"ram:ListResources":                     (*Server).worldSharedResources,
		"ram:GetResourceShareAssociations":      (*Server).worldShareAssociations,
		"route53:ListHostedZones":               (*Server).worldHostedZones,
		"route53:ListResourceRecordSets":        (*Server).worldRecordSets,
		"organizations:DescribeOrganization":    (*Server).worldOrganization,
		"kms:ListKeys":                          (*Server).worldKeys,
		"ecr:DescribeRepositories":              (*Server).worldRepositories,
		"s3:GetBucketPolicy":                    (*Server).worldBucketPolicy,
	} {
		worldHandlers[operation] = handler
	}
}

func (s *Server) worldTransitGateways(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeEC2(writer, "DescribeTransitGateways", "<transitGatewaySet/>", "")
}

func (s *Server) worldTransitGatewayAttachments(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeEC2(writer, "DescribeTransitGatewayAttachments", "<transitGatewayAttachments/>", "")
}

func (s *Server) worldSharedResources(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeRESTJSONBody(writer, `{"resources":[]}`)
}

func (s *Server) worldShareAssociations(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeRESTJSONBody(writer, `{"resourceShareAssociations":[]}`)
}

// Opt-in Route 53 sizes, for the reader's zone and record caps. Unset, the
// world has no hosted zone.
const (
	// EnvHostedZones makes the world serve that many public hosted zones,
	// 100 a page.
	EnvHostedZones = "FAKEAWS_HOSTED_ZONES"
	// EnvZoneRecordPages answers each zone's records in that many pages
	// (one when unset), each holding one CNAME to the world's load balancer
	// (a record the reader stores), every page but the last truncated.
	EnvZoneRecordPages = "FAKEAWS_ZONE_RECORD_PAGES"
)

// WorldRecordTarget is the load balancer name every world zone record
// points at.
const WorldRecordTarget = "versus-1234567890.us-east-1.elb.amazonaws.com"

func envCount(name string) int {
	value, err := strconv.Atoi(os.Getenv(name))
	if err != nil || value < 0 {
		return 0
	}
	return value
}

func worldZoneID(index int) string { return fmt.Sprintf("ZLOADZONE%06d", index) }

func worldZoneName(index int) string { return fmt.Sprintf("zone-%06d.example.com.", index) }

// worldRecordName is the record on page k of a world zone.
func worldRecordName(page, zone int) string { return fmt.Sprintf("p%d.%s", page, worldZoneName(zone)) }

// worldZonePages is how many record pages each world zone answers in.
func worldZonePages() int {
	if pages := envCount(EnvZoneRecordPages); pages > 0 {
		return pages
	}
	return 1
}

// invalidInput answers as Route 53 does for a marker or start name it
// never issued.
func invalidInput(writer http.ResponseWriter, request awsRequest, message string) {
	writeErrorFor(writer, request, http.StatusBadRequest, "InvalidInput", message)
}

func (s *Server) worldHostedZones(writer http.ResponseWriter, request awsRequest, _ world) {
	total := envCount(EnvHostedZones)
	start := 0
	if marker := request.params.Get("marker"); marker != "" {
		// Only a NextMarker this server issued: the first zone of a later
		// page.
		at, err := strconv.Atoi(strings.TrimPrefix(marker, "ZLOADZONE"))
		if err != nil || marker != worldZoneID(at) || at <= 0 || at%100 != 0 || at >= total {
			invalidInput(writer, request, "Invalid marker: "+marker)
			return
		}
		start = at
	}
	end := start + 100
	if end > total {
		end = total
	}
	var zones strings.Builder
	for index := start; index < end; index++ {
		zones.WriteString("<HostedZone>" + xmlText("Id", "/hostedzone/"+worldZoneID(index)) + xmlText("Name", worldZoneName(index)) +
			xmlText("CallerReference", worldZoneID(index)) + "<Config><PrivateZone>false</PrivateZone></Config>" +
			xmlText("ResourceRecordSetCount", strconv.Itoa(worldZonePages()+2)) + "</HostedZone>")
	}
	page := `<IsTruncated>false</IsTruncated>`
	if end < total {
		page = `<IsTruncated>true</IsTruncated>` + xmlText("NextMarker", worldZoneID(end))
	}
	writeRESTXMLBody(writer, `<ListHostedZonesResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><HostedZones>`+zones.String()+
		`</HostedZones>`+page+`<MaxItems>100</MaxItems></ListHostedZonesResponse>`)
}

// worldRecordSets answers a world zone's records: page k holds the CNAME
// p<k>.<zone> to WorldRecordTarget, and every page but the last is
// truncated. A start name or type it never issued is InvalidInput.
func (s *Server) worldRecordSets(writer http.ResponseWriter, request awsRequest, _ world) {
	parts := strings.Split(strings.Trim(request.path, "/"), "/")
	if len(parts) < 3 {
		writeWorldError(writer, request, http.StatusNotFound, "NoSuchHostedZone")
		return
	}
	index, err := strconv.Atoi(strings.TrimPrefix(parts[2], "ZLOADZONE"))
	if err != nil || parts[2] != worldZoneID(index) || index >= envCount(EnvHostedZones) {
		writeWorldError(writer, request, http.StatusNotFound, "NoSuchHostedZone")
		return
	}
	pages := worldZonePages()
	page := 0
	if name := request.params.Get("name"); name != "" {
		at, err := strconv.Atoi(strings.SplitN(strings.TrimPrefix(name, "p"), ".", 2)[0])
		if err != nil || at <= 0 || at >= pages || name != worldRecordName(at, index) || request.params.Get("type") != "CNAME" {
			invalidInput(writer, request, "Invalid start record: "+name)
			return
		}
		page = at
	}
	record := `<ResourceRecordSet>` + xmlText("Name", worldRecordName(page, index)) + xmlText("Type", "CNAME") + xmlText("TTL", "300") +
		`<ResourceRecords><ResourceRecord>` + xmlText("Value", WorldRecordTarget) + `</ResourceRecord></ResourceRecords></ResourceRecordSet>`
	tail := `<IsTruncated>false</IsTruncated>`
	if page+1 < pages {
		tail = `<IsTruncated>true</IsTruncated>` + xmlText("NextRecordName", worldRecordName(page+1, index)) + xmlText("NextRecordType", "CNAME")
	}
	writeRESTXMLBody(writer, `<ListResourceRecordSetsResponse xmlns="https://route53.amazonaws.com/doc/2013-04-01/"><ResourceRecordSets>`+
		record+`</ResourceRecordSets>`+tail+`<MaxItems>300</MaxItems></ListResourceRecordSetsResponse>`)
}

// worldOrganization: a standalone account belongs to no organization.
func (s *Server) worldOrganization(writer http.ResponseWriter, request awsRequest, _ world) {
	writeErrorFor(writer, request, http.StatusBadRequest, "AWSOrganizationsNotInUseException",
		"Your account is not a member of an organization.")
}

func (s *Server) worldKeys(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeJSONBody(writer, `{"Keys":[],"Truncated":false}`)
}

func (s *Server) worldRepositories(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeJSONBody(writer, `{"repositories":[]}`)
}

func (s *Server) worldBucketPolicy(writer http.ResponseWriter, request awsRequest, _ world) {
	writeWorldError(writer, request, http.StatusNotFound, "NoSuchBucketPolicy")
}
