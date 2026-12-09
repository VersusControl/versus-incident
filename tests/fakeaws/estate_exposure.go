package fakeaws

import (
	"net/http"
	"strconv"
	"strings"
)

// Exposure in the estate, shaped after the real survey: every cluster API
// endpoint open to 0.0.0.0/0; security groups open to the world on
// sensitive ports that nothing public uses; the hub's internet-facing load
// balancer listening on 80 and 443 only; the account-level Block Public
// Access never set; buckets with their own blocks off but nothing public;
// a database snapshot shared with one named account; function URL reads
// denied for most functions; an API whose methods authenticate. Beside the
// real shapes, one of each kind the rules must find: the hub's bastion
// has a public address and the world's SSH group, the data account's scratch bucket grants everyone read through
// its ACL, the data account shares an EBS snapshot with everyone, the
// shared-services account publishes a machine image, and the workloads
// API takes GET /orders with no authentication.

func init() {
	registerEstate(map[string]estateHandler{
		"ec2:DescribeSecurityGroups":             (*Server).estateSecurityGroups,
		"ec2:DescribeInstances":                  (*Server).estateInstances,
		"ec2:DescribeNetworkInterfaces":          (*Server).estateNetworkInterfaces,
		"elasticloadbalancing:DescribeListeners": (*Server).estateListeners,
		"s3:GetPublicAccessBlock":                (*Server).estateBucketBlock,
		"s3:GetBucketPolicyStatus":               (*Server).estatePolicyStatus,
		"s3:GetBucketAcl":                        (*Server).estateBucketACL,
		"s3:GetBucketWebsite":                    (*Server).estateBucketWebsite,
		"s3:GetAccountPublicAccessBlock":         (*Server).estateAccountBlock,
		"ec2:DescribeSnapshots":                  (*Server).estateSnapshots,
		"ec2:DescribeImages":                     (*Server).estateImages,
		"rds:DescribeDBSnapshots":                (*Server).estateDBSnapshots,
		"rds:DescribeDBSnapshotAttributes":       (*Server).estateDBSnapshotAttributes,
		"apigateway:GetResources":                (*Server).estateAPIResources,
	})
}

// Estate exposure identifiers tests assert on.
const (
	EstatePublicBucket   = "dat-tmp-8a9b0c"
	EstatePublicSnapshot = "snap-0d4d4d4d4d4d4d4d4"
	EstatePublicImage    = "ami-0c3c3c3c3c3c3c3c3"
	EstateSharedSnapshot = "analytics-db-pre-upgrade"
	EstateOpenAPI        = "abc123"
	EstateDataDBGroup    = "sg-0d0db0d0db0d0db0d"
	EstateBastion        = "i-0b0b0b0b0b0b0b0b0"
	EstateBastionENI     = "eni-0b0b0b0b0b0b0b0b0"
	// EstateNodeENI is a public EKS node's interface in the workloads
	// account, behind a node group that lets in only the cluster group.
	EstateNodeENI   = "eni-0c0c0c0c0c0c0c0c0"
	EstateNodeGroup = "sg-0c0de0c0de0c0de0c"
)

// estateS3Operation names the S3 bucket reads the estate answers itself.
func estateS3Operation(request awsRequest) (string, bool) {
	switch {
	case request.params.Has("publicAccessBlock"):
		return "GetPublicAccessBlock", true
	case request.params.Has("policyStatus"):
		return "GetBucketPolicyStatus", true
	}
	return "", false
}

func ingressFrom(port int, inner string) string {
	return `<item>` + xmlText("ipProtocol", "tcp") + xmlText("fromPort", strconv.Itoa(port)) + xmlText("toPort", strconv.Itoa(port)) + inner + `</item>`
}

// estateInstances answers the hub's one instance, a bastion with a public
// address in the world's public subnet behind the SSH group; the other
// accounts run their nodes outside what the fake models, so they list none.
func (s *Server) estateInstances(writer http.ResponseWriter, call estateCall) {
	reservations := ""
	if call.home() && call.account == EstateHub {
		instance := xmlText("instanceId", EstateBastion) + xmlText("instanceType", "t3.micro") +
			`<instanceState><code>16</code><name>running</name></instanceState>` +
			`<placement>` + xmlText("availabilityZone", call.region+"a") + `</placement>` +
			xmlText("vpcId", WorldVPC) + xmlText("subnetId", WorldSubnet) + xmlText("ipAddress", "198.51.100.7") +
			`<groupSet><item>` + xmlText("groupId", WorldAdminGroup) + xmlText("groupName", "admin-ssh") + `</item></groupSet>` +
			ec2TagSet([][2]string{{"Name", "hub-bastion"}})
		reservations = "<item>" + xmlText("reservationId", "r-0b0b0b0b0b0b0b0b0") + xmlText("ownerId", call.account) +
			"<instancesSet><item>" + instance + "</item></instancesSet></item>"
	}
	writeEC2(writer, "DescribeInstances", "<reservationSet>"+reservations+"</reservationSet>", "")
}

// estateInterface is one network interface in EC2's shape.
func estateInterface(id, instance, publicIP string, groups ...string) string {
	set := ""
	for _, group := range groups {
		set += "<item>" + xmlText("groupId", group) + "</item>"
	}
	item := xmlText("networkInterfaceId", id) + xmlText("subnetId", WorldSubnet) + xmlText("vpcId", WorldVPC) + xmlText("status", "in-use") +
		xmlText("interfaceType", "interface") + "<groupSet>" + set + "</groupSet>"
	if instance != "" {
		item += "<attachment>" + xmlText("instanceId", instance) + xmlText("deviceIndex", "0") + "</attachment>"
	}
	if publicIP != "" {
		item += "<association>" + xmlText("publicIp", publicIP) + "</association>" +
			"<privateIpAddressesSet><item>" + xmlText("privateIpAddress", "10.0.1.10") + xmlText("primary", "true") +
			"<association>" + xmlText("publicIp", publicIP) + "</association></item></privateIpAddressesSet>"
	}
	return "<item>" + item + "</item>"
}

// estateNetworkInterfaces answers the world's interface (a web server's,
// public, behind the web group that opens only 443) in every account, the
// hub bastion's interface and, in workloads, a public EKS node's.
func (s *Server) estateNetworkInterfaces(writer http.ResponseWriter, call estateCall) {
	items := estateInterface("eni-0a1b2c3d", "i-0123456789abcdef0", "203.0.113.10", WorldSecurityGroup)
	switch call.account {
	case EstateHub:
		items += estateInterface(EstateBastionENI, EstateBastion, "198.51.100.7", WorldAdminGroup)
	case EstateWorkloads:
		items += estateInterface(EstateNodeENI, "", "198.51.100.20", EstateNodeGroup)
	}
	writeEC2(writer, "DescribeNetworkInterfaces", "<networkInterfaceSet>"+items+"</networkInterfaceSet>", "")
}

// estateSSHIngress is the admin-ssh group's rule: port 22 from anywhere,
// only in the home Region under EnvEstateFewerCritical.
func estateSSHIngress(call estateCall) string {
	if estateFewerCritical() && !call.home() {
		return ""
	}
	return ingress(22)
}

// estateSecurityGroups answers the world's two groups and, in the data
// account, the database group the survey found open to the world on 5432
// with no public path.
func (s *Server) estateSecurityGroups(writer http.ResponseWriter, call estateCall) {
	groups := `<item>` + xmlText("groupId", WorldSecurityGroup) + xmlText("groupName", "web") + xmlText("vpcId", WorldVPC) + `<ipPermissions>` + ingress(443) + `</ipPermissions></item>` +
		`<item>` + xmlText("groupId", WorldAdminGroup) + xmlText("groupName", "admin-ssh") + xmlText("vpcId", WorldVPC) + `<ipPermissions>` + estateSSHIngress(call) + `</ipPermissions></item>`
	if call.account == EstateWorkloads {
		cluster := `<groups><item>` + xmlText("groupId", "sg-0c1a5e0c1a5e0c1a5") + xmlText("userId", call.account) + `</item></groups>`
		groups += `<item>` + xmlText("groupId", EstateNodeGroup) + xmlText("groupName", "eks-node") + xmlText("vpcId", WorldVPC) +
			`<ipPermissions><item>` + xmlText("ipProtocol", "-1") + cluster + `</item>` + ingressFrom(10250, cluster) + ingressFrom(443, cluster) +
			`</ipPermissions></item>`
	}
	if call.account == EstateData {
		groups += `<item>` + xmlText("groupId", EstateDataDBGroup) + xmlText("groupName", "analytics-db") + xmlText("vpcId", estateVPC(call.account)) +
			`<ipPermissions>` + ingress(5432) + ingressFrom(5432, `<groups><item>`+xmlText("groupId", WorldSecurityGroup)+xmlText("userId", call.account)+`</item></groups>`) +
			`</ipPermissions></item>`
	}
	writeEC2(writer, "DescribeSecurityGroups", `<securityGroupInfo>`+groups+`</securityGroupInfo>`, "")
}

func (s *Server) estateListeners(writer http.ResponseWriter, call estateCall) {
	balancer := call.request.params.Get("LoadBalancerArn")
	var listeners []string
	if call.account == EstateHub && strings.HasSuffix(balancer, "/edge-public/0a1b2c3d4e5f6a7b") {
		listeners = append(listeners, listenerMember(balancer, "1a1a1a1a1a1a1a1a", "HTTP", "80"), listenerMember(balancer, "2b2b2b2b2b2b2b2b", "HTTPS", "443"))
	}
	writeQuery(writer, "DescribeListeners", members("Listeners", listeners))
}

// estateUnblocked are the buckets with no bucket-level Block Public
// Access: one in shared services, two in data.
var estateUnblocked = map[string]bool{"shr-ci-cache-9d0e1f": true, "dat-archive-5d6e7f": true, EstatePublicBucket: true}

func (s *Server) estateBucketBlock(writer http.ResponseWriter, call estateCall) {
	bucket := bucketOf(call.request)
	if estateUnblocked[bucket] {
		writeBody(writer, "application/xml", http.StatusNotFound, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"+`<Error><Code>NoSuchPublicAccessBlockConfiguration</Code>`+
			`<Message>The public access block configuration was not found</Message>`+xmlText("BucketName", bucket)+
			xmlText("RequestId", "0A1B2C3D4E5F6A7B")+xmlText("HostId", "estate-host-id")+`</Error>`)
		return
	}
	writeRESTXMLBody(writer, `<PublicAccessBlockConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`+
		`<BlockPublicAcls>true</BlockPublicAcls><IgnorePublicAcls>true</IgnorePublicAcls>`+
		`<BlockPublicPolicy>true</BlockPublicPolicy><RestrictPublicBuckets>true</RestrictPublicBuckets></PublicAccessBlockConfiguration>`)
}

// estatePolicyStatus is AWS's verdict on each estate bucket policy: none is
// public. The assets bucket's grant to CloudFront and the landing bucket's
// grant to one account are not.
func (s *Server) estatePolicyStatus(writer http.ResponseWriter, call estateCall) {
	bucket := bucketOf(call.request)
	if _, ok := estateBucketPolicies()[bucket]; !ok {
		writeBody(writer, "application/xml", http.StatusNotFound, `<?xml version="1.0" encoding="UTF-8"?>`+"\n"+`<Error><Code>NoSuchBucketPolicy</Code>`+
			`<Message>The bucket policy does not exist</Message>`+xmlText("BucketName", bucket)+xmlText("RequestId", "0A1B2C3D4E5F6A7B")+
			xmlText("HostId", "estate-host-id")+`</Error>`)
		return
	}
	writeRESTXMLBody(writer, `<PolicyStatus xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><IsPublic>false</IsPublic></PolicyStatus>`)
}

func (s *Server) estateBucketACL(writer http.ResponseWriter, call estateCall) {
	owner := strings.Repeat(estateShort(call.account), 22)[:64]
	body := ownerOnlyACL(owner)
	if bucketOf(call.request) == EstatePublicBucket {
		body += `<Grant><Grantee xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:type="Group">` +
			xmlText("URI", "http://acs.amazonaws.com/groups/global/AllUsers") + `</Grantee>` + xmlText("Permission", "READ") + `</Grant>`
	}
	writeRESTXMLBody(writer, body+`</AccessControlList></AccessControlPolicy>`)
}

func (s *Server) estateBucketWebsite(writer http.ResponseWriter, call estateCall) {
	noWebsite(writer, bucketOf(call.request))
}

func (s *Server) estateAccountBlock(writer http.ResponseWriter, call estateCall) {
	noAccountBlock(writer, call.account)
}

func (s *Server) estateSnapshots(writer http.ResponseWriter, call estateCall) {
	items := ""
	if call.home() && call.account == EstateData && call.request.params.Get("RestorableBy.1") == "all" && call.request.params.Get("Owner.1") == "self" {
		items = "<item>" + xmlText("snapshotId", EstatePublicSnapshot) + xmlText("volumeId", "vol-0d4d4d4d4d4d4d4d4") + xmlText("status", "completed") +
			xmlText("volumeSize", "100") + xmlText("ownerId", call.account) + xmlText("encrypted", "false") +
			xmlText("startTime", isoMillis(call.now.Add(-days(30)))) + ec2TagSet([][2]string{{"Name", "etl-export-scratch"}}) + "</item>"
	}
	writeEC2(writer, "DescribeSnapshots", "<snapshotSet>"+items+foreignPublicSnapshot(call.request)+"</snapshotSet>", "")
}

func (s *Server) estateImages(writer http.ResponseWriter, call estateCall) {
	items := ""
	if call.home() && call.account == EstateShared && call.request.params.Get("ExecutableBy.1") == "all" {
		items = "<item>" + xmlText("imageId", EstatePublicImage) + xmlText("name", "ci-runner-2026-10") + xmlText("imageState", "available") +
			xmlText("imageOwnerId", call.account) + xmlText("isPublic", "true") + xmlText("architecture", "x86_64") + "</item>"
	}
	writeEC2(writer, "DescribeImages", "<imagesSet>"+items+"</imagesSet>", "")
}

func (s *Server) estateDBSnapshots(writer http.ResponseWriter, call estateCall) {
	members := ""
	if call.home() && call.account == EstateData {
		members = "<DBSnapshot>" + xmlText("DBSnapshotIdentifier", EstateSharedSnapshot) + xmlText("DBInstanceIdentifier", EstateFailedOverDB) +
			xmlText("DBSnapshotArn", call.arn("rds", "snapshot:"+EstateSharedSnapshot)) + xmlText("SnapshotType", "manual") +
			xmlText("Status", "available") + xmlText("Engine", "postgres") + "</DBSnapshot>"
	}
	writeQuery(writer, "DescribeDBSnapshots", "<DBSnapshots>"+members+"</DBSnapshots>")
}

// estateDBSnapshotAttributes shares the data account's snapshot with the
// workloads account only.
func (s *Server) estateDBSnapshotAttributes(writer http.ResponseWriter, call estateCall) {
	id := call.request.params.Get("DBSnapshotIdentifier")
	writeQuery(writer, "DescribeDBSnapshotAttributes", "<DBSnapshotAttributesResult>"+xmlText("DBSnapshotIdentifier", id)+
		"<DBSnapshotAttributes><DBSnapshotAttribute>"+xmlText("AttributeName", "restore")+
		"<AttributeValues>"+xmlText("AttributeValue", EstateWorkloads)+"</AttributeValues></DBSnapshotAttribute></DBSnapshotAttributes></DBSnapshotAttributesResult>")
}

// estateAPIResources answers every estate account's API: in workloads,
// GET /orders takes calls with no authentication; elsewhere every method
// uses IAM. CORS preflight methods never authenticate.
func (s *Server) estateAPIResources(writer http.ResponseWriter, call estateCall) {
	get := map[string]any{"httpMethod": "GET", "authorizationType": "AWS_IAM", "apiKeyRequired": false}
	if call.account == EstateWorkloads {
		get = map[string]any{"httpMethod": "GET", "authorizationType": "NONE", "apiKeyRequired": false}
	}
	writeRESTJSONBody(writer, mustJSON(map[string]any{"item": []any{
		map[string]any{"id": "r00000", "path": "/"},
		map[string]any{"id": "r0a1b2", "parentId": "r00000", "path": "/orders", "pathPart": "orders", "resourceMethods": map[string]any{
			"GET":     get,
			"POST":    map[string]any{"httpMethod": "POST", "authorizationType": "AWS_IAM", "apiKeyRequired": false},
			"OPTIONS": map[string]any{"httpMethod": "OPTIONS", "authorizationType": "NONE", "apiKeyRequired": false},
		}},
	}}))
}
