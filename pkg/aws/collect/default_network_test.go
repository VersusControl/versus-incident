package collect

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// defaultNetworkAnswers are EC2 Describe answers in the shape AWS sends
// for a Region holding its default VPC network and one VPC the user built,
// with its own "default" security group, main route table and default
// network ACL. Only the default VPC's set carries the AWS default fields
// the collector reads (isDefault, defaultForAz, main, default).
var defaultNetworkAnswers = map[string]string{
	"DescribeVpcs": `<vpcSet>
<item><vpcId>vpc-0d1e2f3a4b5c6d7e8</vpcId><ownerId>` + productionAccount + `</ownerId><state>available</state><cidrBlock>172.31.0.0/16</cidrBlock>
<cidrBlockAssociationSet><item><cidrBlock>172.31.0.0/16</cidrBlock><associationId>vpc-cidr-assoc-0a1</associationId><cidrBlockState><state>associated</state></cidrBlockState></item></cidrBlockAssociationSet>
<dhcpOptionsId>dopt-0a1b2c3d</dhcpOptionsId><instanceTenancy>default</instanceTenancy><isDefault>true</isDefault><blockPublicAccessStates><internetGatewayBlockMode>off</internetGatewayBlockMode></blockPublicAccessStates></item>
<item><vpcId>vpc-0b0b0b0b0b0b0b0b0</vpcId><ownerId>` + productionAccount + `</ownerId><state>available</state><cidrBlock>10.20.0.0/16</cidrBlock>
<dhcpOptionsId>dopt-0a1b2c3d</dhcpOptionsId><instanceTenancy>default</instanceTenancy><isDefault>false</isDefault><tagSet><item><key>Name</key><value>app</value></item></tagSet></item>
</vpcSet>`,
	"DescribeSubnets": `<subnetSet>
<item><subnetId>subnet-0aaa1111</subnetId><subnetArn>arn:aws:ec2:` + testRegion + `:` + productionAccount + `:subnet/subnet-0aaa1111</subnetArn><state>available</state><ownerId>` + productionAccount + `</ownerId><vpcId>vpc-0d1e2f3a4b5c6d7e8</vpcId><cidrBlock>172.31.0.0/20</cidrBlock><availableIpAddressCount>4091</availableIpAddressCount><availabilityZone>` + testRegion + `a</availabilityZone><availabilityZoneId>use1-az1</availabilityZoneId><defaultForAz>true</defaultForAz><mapPublicIpOnLaunch>true</mapPublicIpOnLaunch><assignIpv6AddressOnCreation>false</assignIpv6AddressOnCreation></item>
<item><subnetId>subnet-0bbb2222</subnetId><subnetArn>arn:aws:ec2:` + testRegion + `:` + productionAccount + `:subnet/subnet-0bbb2222</subnetArn><state>available</state><ownerId>` + productionAccount + `</ownerId><vpcId>vpc-0b0b0b0b0b0b0b0b0</vpcId><cidrBlock>10.20.1.0/24</cidrBlock><availableIpAddressCount>251</availableIpAddressCount><availabilityZone>` + testRegion + `a</availabilityZone><availabilityZoneId>use1-az1</availabilityZoneId><defaultForAz>false</defaultForAz><mapPublicIpOnLaunch>false</mapPublicIpOnLaunch></item>
</subnetSet>`,
	"DescribeRouteTables": `<routeTableSet>
<item><routeTableId>rtb-0default1</routeTableId><vpcId>vpc-0d1e2f3a4b5c6d7e8</vpcId><ownerId>` + productionAccount + `</ownerId>
<routeSet><item><destinationCidrBlock>172.31.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId><state>active</state><origin>CreateRouteTable</origin></item>
<item><destinationCidrBlock>0.0.0.0/0</destinationCidrBlock><gatewayId>igw-0default1</gatewayId><state>active</state><origin>CreateRoute</origin></item></routeSet>
<associationSet><item><routeTableAssociationId>rtbassoc-0d1</routeTableAssociationId><routeTableId>rtb-0default1</routeTableId><main>true</main><associationState><state>associated</state></associationState></item></associationSet><tagSet/></item>
<item><routeTableId>rtb-0built1</routeTableId><vpcId>vpc-0b0b0b0b0b0b0b0b0</vpcId><ownerId>` + productionAccount + `</ownerId>
<routeSet><item><destinationCidrBlock>10.20.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId><state>active</state><origin>CreateRouteTable</origin></item></routeSet>
<associationSet><item><routeTableAssociationId>rtbassoc-0b1</routeTableAssociationId><routeTableId>rtb-0built1</routeTableId><main>true</main><associationState><state>associated</state></associationState></item></associationSet><tagSet/></item>
<item><routeTableId>rtb-0built2</routeTableId><vpcId>vpc-0b0b0b0b0b0b0b0b0</vpcId><ownerId>` + productionAccount + `</ownerId>
<routeSet><item><destinationCidrBlock>10.20.0.0/16</destinationCidrBlock><gatewayId>local</gatewayId><state>active</state><origin>CreateRouteTable</origin></item></routeSet>
<associationSet><item><routeTableAssociationId>rtbassoc-0b2</routeTableAssociationId><routeTableId>rtb-0built2</routeTableId><subnetId>subnet-0bbb2222</subnetId><main>false</main><associationState><state>associated</state></associationState></item></associationSet><tagSet/></item>
</routeTableSet>`,
	"DescribeInternetGateways": `<internetGatewaySet>
<item><internetGatewayId>igw-0default1</internetGatewayId><ownerId>` + productionAccount + `</ownerId><attachmentSet><item><vpcId>vpc-0d1e2f3a4b5c6d7e8</vpcId><state>available</state></item></attachmentSet><tagSet/></item>
<item><internetGatewayId>igw-0built1</internetGatewayId><ownerId>` + productionAccount + `</ownerId><attachmentSet><item><vpcId>vpc-0b0b0b0b0b0b0b0b0</vpcId><state>available</state></item></attachmentSet><tagSet/></item>
</internetGatewaySet>`,
	"DescribeNatGateways": `<natGatewaySet/>`,
	"DescribeSecurityGroups": `<securityGroupInfo>
<item><ownerId>` + productionAccount + `</ownerId><groupId>sg-0default1</groupId><groupName>default</groupName><groupDescription>default VPC security group</groupDescription><vpcId>vpc-0d1e2f3a4b5c6d7e8</vpcId>
<ipPermissions><item><ipProtocol>-1</ipProtocol><groups><item><userId>` + productionAccount + `</userId><groupId>sg-0default1</groupId></item></groups><ipRanges/><ipv6Ranges/><prefixListIds/></item></ipPermissions>
<ipPermissionsEgress><item><ipProtocol>-1</ipProtocol><groups/><ipRanges><item><cidrIp>0.0.0.0/0</cidrIp></item></ipRanges><ipv6Ranges/><prefixListIds/></item></ipPermissionsEgress></item>
<item><ownerId>` + productionAccount + `</ownerId><groupId>sg-0built1</groupId><groupName>default</groupName><groupDescription>default VPC security group</groupDescription><vpcId>vpc-0b0b0b0b0b0b0b0b0</vpcId><ipPermissions/><ipPermissionsEgress/></item>
<item><ownerId>` + productionAccount + `</ownerId><groupId>sg-0built2</groupId><groupName>web</groupName><groupDescription>web tier</groupDescription><vpcId>vpc-0b0b0b0b0b0b0b0b0</vpcId><ipPermissions/><ipPermissionsEgress/></item>
</securityGroupInfo>`,
	"DescribeNetworkInterfaces": `<networkInterfaceSet/>`,
	"DescribeVpcEndpoints":      `<vpcEndpointSet/>`,
	"DescribeNetworkAcls": `<networkAclSet>
<item><networkAclId>acl-0default1</networkAclId><vpcId>vpc-0d1e2f3a4b5c6d7e8</vpcId><default>true</default><ownerId>` + productionAccount + `</ownerId><entrySet/>
<associationSet><item><networkAclAssociationId>aclassoc-0d1</networkAclAssociationId><networkAclId>acl-0default1</networkAclId><subnetId>subnet-0aaa1111</subnetId></item></associationSet><tagSet/></item>
<item><networkAclId>acl-0built1</networkAclId><vpcId>vpc-0b0b0b0b0b0b0b0b0</vpcId><default>true</default><ownerId>` + productionAccount + `</ownerId><entrySet/><associationSet/><tagSet/></item>
<item><networkAclId>acl-0built2</networkAclId><vpcId>vpc-0b0b0b0b0b0b0b0b0</vpcId><default>false</default><ownerId>` + productionAccount + `</ownerId><entrySet/>
<associationSet><item><networkAclAssociationId>aclassoc-0b2</networkAclAssociationId><networkAclId>acl-0built2</networkAclId><subnetId>subnet-0bbb2222</subnetId></item></associationSet><tagSet/></item>
</networkAclSet>`,
}

// ec2Answers answers EC2 Query calls from a table, by action.
type ec2Answers map[string]string

func (answers ec2Answers) RoundTrip(request *http.Request) (*http.Response, error) {
	body, err := io.ReadAll(request.Body)
	if err != nil {
		return nil, err
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		return nil, err
	}
	action := form.Get("Action")
	inner, ok := answers[action]
	status := http.StatusOK
	payload := `<` + action + `Response xmlns="http://ec2.amazonaws.com/doc/2016-11-15/"><requestId>req-1</requestId>` + inner + `</` + action + `Response>`
	if !ok {
		status = http.StatusBadRequest
		payload = `<Response><Errors><Error><Code>InvalidAction</Code><Message>not answered: ` + action + `</Message></Error></Errors><RequestID>req-1</RequestID></Response>`
	}
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"text/xml"}},
		Body: io.NopCloser(strings.NewReader(payload)), Request: request}, nil
}

func defaultNetworkCall(service string) *call {
	return &call{env: env{account: productionAccount, region: testRegion, credentials: testCredentials(productionAccount),
		httpClient: &http.Client{Transport: ec2Answers(defaultNetworkAnswers)}},
		unit: model.Unit{Account: productionAccount, Region: testRegion, Service: service}, partition: "aws", endpointRegion: testRegion}
}

// The network reads mark each part of the default VPC network AWS creates
// from the Describe answers they already get: the default VPC (isDefault),
// its default subnet (defaultForAz), the internet gateway attached to it,
// and, in every VPC, the main route table, the "default" security group
// and the default network ACL. Nothing the user built is marked: the built
// VPC, its subnet, gateway, other route table, group and network ACL.
func TestNetworkReadsMarkTheDefaultNetwork(t *testing.T) {
	network, err := collectVPC(context.Background(), defaultNetworkCall("vpc"))
	if err != nil {
		t.Fatal(err)
	}
	acls, err := collectNetworkACLs(context.Background(), defaultNetworkCall(serviceNetworkACLs))
	if err != nil {
		t.Fatal(err)
	}
	marked := map[string]bool{}
	for _, resource := range append(network.resources, acls.resources...) {
		marked[resource.Attributes[model.AttrID]] = model.Sanitize(resource).Attributes[model.AttrDefault] == "yes"
	}
	for id, want := range map[string]bool{
		"vpc-0d1e2f3a4b5c6d7e8": true, "subnet-0aaa1111": true, "igw-0default1": true,
		"rtb-0default1": true, "sg-0default1": true, "acl-0default1": true,
		// A built VPC's own defaults are marked; only the default VPC's
		// set is left out of the Region choices.
		"rtb-0built1": true, "sg-0built1": true, "acl-0built1": true,
		"vpc-0b0b0b0b0b0b0b0b0": false, "subnet-0bbb2222": false, "igw-0built1": false,
		"rtb-0built2": false, "sg-0built2": false, "acl-0built2": false,
	} {
		got, read := marked[id]
		if !read {
			t.Errorf("%s not read", id)
			continue
		}
		if got != want {
			t.Errorf("%s marked default = %v; want %v", id, got, want)
		}
	}
}
