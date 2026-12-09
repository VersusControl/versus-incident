package fakeaws

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// The world's exposure reads: the VPC's default network ACL, the load
// balancer's web listener, no function URL, an API whose methods all
// authenticate, no public snapshot or image, and the account's Block
// Public Access left unset, as on a new account. With the world's public
// bucket that makes one public bucket; the web server's public address
// reaches only port 443, so no sensitive port is exposed.

func init() {
	for operation, handler := range map[string]worldHandler{
		"ec2:DescribeNetworkAcls":                 (*Server).worldNetworkACLs,
		"ec2:DescribeSnapshots":                   (*Server).worldNoSnapshots,
		"ec2:DescribeImages":                      (*Server).worldNoImages,
		"elasticloadbalancing:DescribeListeners":  (*Server).worldListeners,
		"rds:DescribeDBSnapshots":                 (*Server).worldDBSnapshots,
		"rds:DescribeDBClusterSnapshots":          (*Server).worldNoDBClusterSnapshots,
		"lambda:ListFunctionUrlConfigs":           (*Server).worldFunctionURLs,
		"apigateway:GetResources":                 (*Server).worldAPIResources,
		"apigateway:GetApis":                      (*Server).worldHTTPAPIs,
		"apigateway:GetRoutes":                    (*Server).worldHTTPRoutes,
		"s3:GetBucketAcl":                         (*Server).worldBucketACL,
		"s3:GetBucketWebsite":                     (*Server).worldBucketWebsite,
		"s3:GetAccountPublicAccessBlock":          (*Server).worldAccountPublicAccessBlock,
		"rds:DescribeDBSnapshotAttributes":        (*Server).worldDBSnapshotAttributes,
		"rds:DescribeDBClusterSnapshotAttributes": (*Server).worldNoDBSnapshotAttributes,
	} {
		worldHandlers[operation] = handler
	}
}

// exposureOperation names the REST operations of the exposure reads that
// the method and path alone carry.
func exposureOperation(request awsRequest, service, path string, parts []string) (string, bool) {
	query := request.params
	switch service {
	case "lambda":
		if len(parts) == 4 && parts[0] == "2021-10-31" && parts[3] == "urls" {
			return "ListFunctionUrlConfigs", true
		}
	case "apigateway":
		switch {
		case len(parts) == 3 && parts[0] == "restapis" && parts[2] == "resources":
			return "GetResources", true
		case path == "/v2/apis":
			return "GetApis", true
		case len(parts) == 4 && parts[0] == "v2" && parts[1] == "apis" && parts[3] == "routes":
			return "GetRoutes", true
		}
	case "s3":
		switch {
		case path == "/v20180820/configuration/publicAccessBlock":
			return "GetAccountPublicAccessBlock", true
		case query.Has("acl"):
			return "GetBucketAcl", true
		case query.Has("website"):
			return "GetBucketWebsite", true
		}
	}
	return "", false
}

// aclEntry is one network ACL entry in EC2's shape.
func aclEntry(number, protocol, action string, egress bool, cidr string, ports ...string) string {
	direction := "false"
	if egress {
		direction = "true"
	}
	entry := xmlText("ruleNumber", number) + xmlText("protocol", protocol) + xmlText("ruleAction", action) +
		xmlText("egress", direction) + xmlText("cidrBlock", cidr)
	if len(ports) == 2 {
		entry += "<portRange>" + xmlText("from", ports[0]) + xmlText("to", ports[1]) + "</portRange>"
	}
	return "<item>" + entry + "</item>"
}

// defaultACLEntries are the entries of a VPC's default network ACL: every
// protocol in and out, then the implicit deny AWS lists as rule 32767.
func defaultACLEntries() string {
	return aclEntry("100", "-1", "allow", false, "0.0.0.0/0") + aclEntry("32767", "-1", "deny", false, "0.0.0.0/0") +
		aclEntry("100", "-1", "allow", true, "0.0.0.0/0") + aclEntry("32767", "-1", "deny", true, "0.0.0.0/0")
}

func (s *Server) worldNetworkACLs(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeEC2(writer, "DescribeNetworkAcls", `<networkAclSet><item>`+xmlText("networkAclId", "acl-0a1b2c3d")+xmlText("vpcId", WorldVPC)+
		xmlText("default", "true")+`<entrySet>`+defaultACLEntries()+`</entrySet>`+
		`<associationSet><item>`+xmlText("networkAclAssociationId", "aclassoc-0a1b2c3d")+xmlText("networkAclId", "acl-0a1b2c3d")+
		xmlText("subnetId", WorldSubnet)+`</item></associationSet><tagSet/></item></networkAclSet>`, "")
}

// foreignPublicSnapshot is another account's public snapshot, which a
// DescribeSnapshots call without Owner=self lists too, as AWS does.
func foreignPublicSnapshot(request awsRequest) string {
	if request.params.Get("Owner.1") == "self" || request.params.Get("RestorableBy.1") != "all" {
		return ""
	}
	return "<item>" + xmlText("snapshotId", ForeignPublicSnapshot) + xmlText("ownerId", "555500009999") + xmlText("status", "completed") + "</item>"
}

// ForeignPublicSnapshot is the public snapshot of an account Versus does not
// read: a read that forgets Owner=self would report it.
const ForeignPublicSnapshot = "snap-0f0f0f0f0f0f0f0f0"

// WorldPublicImage is the image SetWorldImagePublic publishes.
const WorldPublicImage = "ami-0a1b2c3d4e5f60001"

// SetWorldImagePublic makes the world publish WorldPublicImage to every
// account.
func (s *Server) SetWorldImagePublic(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.worldImagePublic = on
}

// SetWorldLoadBalancerAddressType sets the world load balancer's
// IpAddressType as AWS names it: ipv4 (the default), dualstack or
// dualstack-without-public-ipv4.
func (s *Server) SetWorldLoadBalancerAddressType(addressType string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.worldLoadBalancerAddressType = addressType
}

// SetDBSnapshotCreated gives the world's index-th manual database snapshot
// a creation time.
func (s *Server) SetDBSnapshotCreated(index int, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dbSnapshotCreated == nil {
		s.dbSnapshotCreated = map[int]time.Time{}
	}
	s.dbSnapshotCreated[index] = at
}

// SetDBSnapshotRefused refuses the attribute read of the world's index-th
// manual database snapshot, every time.
func (s *Server) SetDBSnapshotRefused(index int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dbSnapshotFailing == nil {
		s.dbSnapshotFailing = map[int]bool{}
	}
	s.dbSnapshotFailing[index] = true
}

// SetDBSnapshotPublic shares the world's index-th manual database snapshot
// with everyone.
func (s *Server) SetDBSnapshotPublic(index int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dbSnapshotPublic == nil {
		s.dbSnapshotPublic = map[int]bool{}
	}
	s.dbSnapshotPublic[index] = true
}

func (s *Server) worldNoSnapshots(writer http.ResponseWriter, request awsRequest, _ world) {
	writeEC2(writer, "DescribeSnapshots", "<snapshotSet>"+foreignPublicSnapshot(request)+"</snapshotSet>", "")
}

func (s *Server) worldNoImages(writer http.ResponseWriter, request awsRequest, _ world) {
	s.mu.Lock()
	public := s.worldImagePublic
	s.mu.Unlock()
	items := ""
	if public && request.params.Get("ExecutableBy.1") == "all" {
		items = "<item>" + xmlText("imageId", WorldPublicImage) + xmlText("name", "versus-base") + xmlText("imageState", "available") + "</item>"
	}
	writeEC2(writer, "DescribeImages", "<imagesSet>"+items+"</imagesSet>", "")
}

func listenerMember(balancer, id, protocol, port string) string {
	listener := strings.Replace(balancer, ":loadbalancer/", ":listener/", 1) + "/" + id
	return xmlText("ListenerArn", listener) + xmlText("LoadBalancerArn", balancer) + xmlText("Port", port) + xmlText("Protocol", protocol)
}

func (s *Server) worldListeners(writer http.ResponseWriter, request awsRequest, w world) {
	balancer := request.params.Get("LoadBalancerArn")
	var listeners []string
	if balancer == w.loadBalancerARN() {
		listeners = append(listeners, listenerMember(balancer, "0a0a0a0a0a0a0a0a", "HTTP", "80"))
	}
	writeQuery(writer, "DescribeListeners", members("Listeners", listeners))
}

// SetDBSnapshots gives the world n manual database snapshots, served in
// pages of 100; the first is shared with everyone, the rest with no one.
func (s *Server) SetDBSnapshots(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dbSnapshots = n
}

// WorldDBSnapshot names the world's i-th manual database snapshot.
func WorldDBSnapshot(index int) string { return "versus-db-manual-" + strconv.Itoa(index) }

func (s *Server) worldDBSnapshots(writer http.ResponseWriter, request awsRequest, w world) {
	s.mu.Lock()
	count := s.dbSnapshots
	created := map[string]time.Time{}
	for index, at := range s.dbSnapshotCreated {
		created[WorldDBSnapshot(index)] = at
	}
	s.mu.Unlock()
	names := make([]string, 0, count)
	for index := range count {
		names = append(names, WorldDBSnapshot(index))
	}
	page, next := pageOf(names, request.params.Get("Marker"), queryInt(request, "MaxRecords"))
	members := ""
	for _, name := range page {
		when := ""
		if at, ok := created[name]; ok {
			when = xmlText("SnapshotCreateTime", at.UTC().Format(time.RFC3339))
		}
		members += "<DBSnapshot>" + xmlText("DBSnapshotIdentifier", name) + xmlText("DBSnapshotArn", w.arn("rds", "snapshot:"+name)) +
			xmlText("SnapshotType", "manual") + xmlText("Status", "available") + when + "</DBSnapshot>"
	}
	inner := "<DBSnapshots>" + members + "</DBSnapshots>"
	if next != "" {
		inner += xmlText("Marker", next)
	}
	writeQuery(writer, "DescribeDBSnapshots", inner)
}

func (s *Server) worldDBSnapshotAttributes(writer http.ResponseWriter, request awsRequest, _ world) {
	id := request.params.Get("DBSnapshotIdentifier")
	values := ""
	s.mu.Lock()
	public := id == WorldDBSnapshot(0)
	for index := range s.dbSnapshotPublic {
		public = public || id == WorldDBSnapshot(index)
	}
	failing := false
	for index := range s.dbSnapshotFailing {
		failing = failing || id == WorldDBSnapshot(index)
	}
	s.mu.Unlock()
	if failing {
		writeWorldError(writer, request, http.StatusForbidden, "AccessDenied")
		return
	}
	if public {
		values = xmlText("AttributeValue", "all")
	}
	writeQuery(writer, "DescribeDBSnapshotAttributes", "<DBSnapshotAttributesResult>"+xmlText("DBSnapshotIdentifier", id)+
		"<DBSnapshotAttributes><DBSnapshotAttribute>"+xmlText("AttributeName", "restore")+"<AttributeValues>"+values+
		"</AttributeValues></DBSnapshotAttribute></DBSnapshotAttributes></DBSnapshotAttributesResult>")
}

func (s *Server) worldNoDBClusterSnapshots(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeQuery(writer, "DescribeDBClusterSnapshots", "<DBClusterSnapshots/>")
}

func (s *Server) worldNoDBSnapshotAttributes(writer http.ResponseWriter, request awsRequest, _ world) {
	writeWorldError(writer, request, http.StatusNotFound, "DBSnapshotNotFound")
}

func (s *Server) worldFunctionURLs(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeRESTJSONBody(writer, `{"FunctionUrlConfigs":[]}`)
}

// worldAPIResources answers the world API's resources: a GET behind IAM,
// a POST behind an authorizer and the CORS preflight, which never
// authenticates.
func (s *Server) worldAPIResources(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeRESTJSONBody(writer, mustJSON(map[string]any{"item": []any{map[string]any{
		"id": "r0a1b2", "path": "/orders", "pathPart": "orders",
		"resourceMethods": map[string]any{
			"GET":     map[string]any{"httpMethod": "GET", "authorizationType": "AWS_IAM", "apiKeyRequired": false},
			"POST":    map[string]any{"httpMethod": "POST", "authorizationType": "CUSTOM", "authorizerId": "auth01", "apiKeyRequired": false},
			"OPTIONS": map[string]any{"httpMethod": "OPTIONS", "authorizationType": "NONE", "apiKeyRequired": false},
		},
	}}}))
}

// SetHTTPAPIs makes the world list count HTTP APIs, none of whose routes
// is open; failAfter above zero fails the listing page after that many:
// refused, or with a passing error when transient.
func (s *Server) SetHTTPAPIs(count, failAfter int, transient bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.httpAPIs, s.httpAPIsFailAfter, s.httpAPIsTransient = count, failAfter, transient
}

// SetHTTPAPICreated gives the world's index-th HTTP API a creation time.
func (s *Server) SetHTTPAPICreated(index int, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.httpAPICreated == nil {
		s.httpAPICreated = map[int]time.Time{}
	}
	s.httpAPICreated[index] = at
}

// WorldHTTPAPI is the ID of the world's index-th HTTP API.
func WorldHTTPAPI(index int) string { return fmt.Sprintf("h%05d", index) }

func (s *Server) worldHTTPAPIs(writer http.ResponseWriter, request awsRequest, _ world) {
	s.mu.Lock()
	count, failAfter, transient := s.httpAPIs, s.httpAPIsFailAfter, s.httpAPIsTransient
	created := map[int]time.Time{}
	for index, at := range s.httpAPICreated {
		created[index] = at
	}
	s.mu.Unlock()
	start, _ := strconv.Atoi(request.params.Get("nextToken"))
	size, _ := strconv.Atoi(request.params.Get("maxResults"))
	if size <= 0 {
		size = 100
	}
	if failAfter > 0 && start >= failAfter*size {
		if transient {
			writeErrorFor(writer, request, http.StatusServiceUnavailable, "ServiceUnavailableException", "listing failed")
			return
		}
		writeErrorFor(writer, request, http.StatusForbidden, "AccessDeniedException", "listing refused")
		return
	}
	var items []string
	for index := start; index < count && index < start+size; index++ {
		when := ""
		if at, ok := created[index]; ok {
			when = fmt.Sprintf(`,"createdDate":%q`, at.UTC().Format(time.RFC3339))
		}
		items = append(items, fmt.Sprintf(`{"apiId":%q,"name":%q,"protocolType":"HTTP"%s}`, WorldHTTPAPI(index), "api-"+WorldHTTPAPI(index), when))
	}
	body := `{"items":[` + strings.Join(items, ",") + `]`
	if start+size < count {
		body += `,"nextToken":"` + strconv.Itoa(start+size) + `"`
	}
	writeRESTJSONBody(writer, body+"}")
}

func (s *Server) worldHTTPRoutes(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeRESTJSONBody(writer, `{"items":[]}`)
}

// ownerOnlyACL is a bucket ACL that grants only its owner.
func ownerOnlyACL(owner string) string {
	return `<AccessControlPolicy xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Owner>` + xmlText("ID", owner) + `</Owner><AccessControlList>` +
		`<Grant><Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="CanonicalUser">` + xmlText("ID", owner) + `</Grantee>` +
		xmlText("Permission", "FULL_CONTROL") + `</Grant>`
}

func (s *Server) worldBucketACL(writer http.ResponseWriter, _ awsRequest, _ world) {
	writeRESTXMLBody(writer, ownerOnlyACL("versus")+`</AccessControlList></AccessControlPolicy>`)
}

// noWebsite is S3's answer for a bucket that hosts no website.
func noWebsite(writer http.ResponseWriter, bucket string) {
	writeBody(writer, "application/xml", http.StatusNotFound, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"+`<Error><Code>NoSuchWebsiteConfiguration</Code>`+
		`<Message>The specified bucket does not have a website configuration</Message>`+xmlText("BucketName", bucket)+
		xmlText("RequestId", "0A1B2C3D4E5F6A7B")+xmlText("HostId", "fixture-host-id")+`</Error>`)
}

func (s *Server) worldBucketWebsite(writer http.ResponseWriter, request awsRequest, _ world) {
	noWebsite(writer, bucketOf(request))
}

// noAccountBlock is S3 Control's answer for an account whose Block Public
// Access was never set: its error is wrapped in an ErrorResponse.
func noAccountBlock(writer http.ResponseWriter, account string) {
	writeBody(writer, "application/xml", http.StatusNotFound, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"+`<ErrorResponse><Error>`+
		`<Code>NoSuchPublicAccessBlockConfiguration</Code><Message>The public access block configuration was not found</Message>`+
		xmlText("AccountId", account)+`</Error>`+xmlText("RequestId", "0A1B2C3D4E5F6A7B")+xmlText("HostId", "fixture-host-id")+`</ErrorResponse>`)
}

func (s *Server) worldAccountPublicAccessBlock(writer http.ResponseWriter, _ awsRequest, w world) {
	noAccountBlock(writer, w.account)
}
