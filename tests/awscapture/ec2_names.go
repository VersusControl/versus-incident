// Code generated from the AWS SDK for Go v2 EC2 deserializers. DO NOT EDIT.

package awscapture

// ec2Names are, by EC2 type, the XML element names that differ from the
// Go field names.
var ec2Names = map[string]map[string]string{
	"Address":                           {"Tags": "tagSet"},
	"DescribeAddressesOutput":           {"Addresses": "addressesSet"},
	"DescribeInstancesOutput":           {"Reservations": "reservationSet"},
	"DescribeInternetGatewaysOutput":    {"InternetGateways": "internetGatewaySet"},
	"DescribeManagedPrefixListsOutput":  {"PrefixLists": "prefixListSet"},
	"DescribeNatGatewaysOutput":         {"NatGateways": "natGatewaySet"},
	"DescribeNetworkAclsOutput":         {"NetworkAcls": "networkAclSet"},
	"DescribeNetworkInterfacesOutput":   {"NetworkInterfaces": "networkInterfaceSet"},
	"DescribeRouteTablesOutput":         {"RouteTables": "routeTableSet"},
	"DescribeSecurityGroupsOutput":      {"SecurityGroups": "securityGroupInfo"},
	"DescribeSubnetsOutput":             {"Subnets": "subnetSet"},
	"DescribeVpcEndpointsOutput":        {"VpcEndpoints": "vpcEndpointSet"},
	"DescribeVpcsOutput":                {"Vpcs": "vpcSet"},
	"DnsOptions":                        {"PrivateDnsSpecifiedDomains": "privateDnsSpecifiedDomainSet"},
	"GetManagedPrefixListEntriesOutput": {"Entries": "entrySet"},
	"Instance":                          {"BlockDeviceMappings": "blockDeviceMapping", "ElasticGpuAssociations": "elasticGpuAssociationSet", "ElasticInferenceAcceleratorAssociations": "elasticInferenceAcceleratorAssociationSet", "Licenses": "licenseSet", "NetworkInterfaces": "networkInterfaceSet", "PublicDnsName": "dnsName", "PublicIpAddress": "ipAddress", "SecondaryInterfaces": "secondaryInterfaceSet", "SecurityGroups": "groupSet", "State": "instanceState", "StateTransitionReason": "reason", "Tags": "tagSet"},
	"InstanceNetworkInterface":          {"Groups": "groupSet", "Ipv4Prefixes": "ipv4PrefixSet", "Ipv6Addresses": "ipv6AddressesSet", "Ipv6Prefixes": "ipv6PrefixSet", "PrivateIpAddresses": "privateIpAddressesSet"},
	"InstanceSecondaryInterface":        {"PrivateIpAddresses": "privateIpAddressSet"},
	"InternetGateway":                   {"Attachments": "attachmentSet", "Tags": "tagSet"},
	"IpPermission":                      {"UserIdGroupPairs": "groups"},
	"ManagedPrefixList":                 {"Tags": "tagSet"},
	"NatGateway":                        {"AttachedAppliances": "attachedApplianceSet", "NatGatewayAddresses": "natGatewayAddressSet", "Tags": "tagSet"},
	"NetworkAcl":                        {"Associations": "associationSet", "Entries": "entrySet", "IsDefault": "default", "Tags": "tagSet"},
	"NetworkInterface":                  {"AssociatedSubnets": "associatedSubnetSet", "Groups": "groupSet", "Ipv4Prefixes": "ipv4PrefixSet", "Ipv6Addresses": "ipv6AddressesSet", "Ipv6Prefixes": "ipv6PrefixSet", "PrivateIpAddresses": "privateIpAddressesSet"},
	"ProductCode":                       {"ProductCodeId": "productCode", "ProductCodeType": "type"},
	"Reservation":                       {"Groups": "groupSet", "Instances": "instancesSet"},
	"RouteTable":                        {"Associations": "associationSet", "PropagatingVgws": "propagatingVgwSet", "Routes": "routeSet", "Tags": "tagSet"},
	"SecurityGroup":                     {"Description": "groupDescription", "Tags": "tagSet"},
	"Subnet":                            {"Tags": "tagSet"},
	"SubnetIpPrefixes":                  {"IpPrefixes": "ipPrefixSet"},
	"Vpc":                               {"Tags": "tagSet"},
	"VpcEncryptionControl":              {"Tags": "tagSet"},
	"VpcEndpoint":                       {"DnsEntries": "dnsEntrySet", "Groups": "groupSet", "Ipv4Prefixes": "ipv4PrefixSet", "Ipv6Prefixes": "ipv6PrefixSet", "NetworkInterfaceIds": "networkInterfaceIdSet", "PayerResponsibilities": "payerResponsibilitySet", "RouteTableIds": "routeTableIdSet", "SubnetIds": "subnetIdSet", "Tags": "tagSet"},
}
