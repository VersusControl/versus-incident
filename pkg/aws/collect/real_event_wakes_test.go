package collect

import (
	"slices"
	"testing"

	"github.com/VersusControl/versus-incident/pkg/aws/changes"
	"github.com/VersusControl/versus-incident/pkg/aws/model"
)

// realEvent is one of the write events the busy real accounts' CloudTrail
// held most in a day (the top 30 names of each, and a few rarer ones that
// share a word with what a unit reads), with how many there were
// in each account, how many of them failed, and the units it re-reads when
// it succeeds.
type realEvent struct {
	source, name string
	// perDay and failed are by account: data, development, staging.
	perDay, failed [3]int
	wakes          []string
}

// realEvents are the busy accounts' top write events over one real day.
var realEvents = []realEvent{
	{"ssm.amazonaws.com", "UpdateInstanceInformation", [3]int{3912, 11372, 11755}, [3]int{}, nil},
	{"config.amazonaws.com", "PutEvaluations", [3]int{3417, 1867, 2489}, [3]int{}, nil},
	{"ec2.amazonaws.com", "CreateFleet", [3]int{2145, 199, 431}, [3]int{2018, 108, 210}, []string{"ec2", "vpc"}},
	{"glue.amazonaws.com", "UpdateTable", [3]int{1625, 0, 0}, [3]int{1, 0, 0}, nil},
	{"logs.amazonaws.com", "CreateLogStream", [3]int{1240, 1927, 387}, [3]int{95, 1, 0}, nil},
	{"ec2.amazonaws.com", "DeleteNetworkInterface", [3]int{1112, 644, 736}, [3]int{526, 341, 133}, []string{"vpc"}},
	{"ec2.amazonaws.com", "CreateTags", [3]int{720, 281, 831}, [3]int{}, []string{"tagging"}},
	{"ec2.amazonaws.com", "CreateNetworkInterface", [3]int{654, 401, 526}, [3]int{192, 192, 192}, []string{"vpc"}},
	{"ec2.amazonaws.com", "AttachNetworkInterface", [3]int{462, 206, 323}, [3]int{}, []string{"vpc"}},
	{"ec2.amazonaws.com", "NetworkInterfaceAttachmentCompleted", [3]int{462, 210, 332}, [3]int{}, nil},
	{"ec2.amazonaws.com", "RunInstances", [3]int{414, 197, 443}, [3]int{288, 111, 213}, []string{"ec2", "vpc"}},
	{"ec2.amazonaws.com", "DeleteLaunchTemplate", [3]int{402, 150, 58}, [3]int{}, nil},
	{"ec2.amazonaws.com", "CreateLaunchTemplate", [3]int{402, 150, 268}, [3]int{0, 0, 210}, nil},
	{"ec2.amazonaws.com", "AttachVolume", [3]int{378, 0, 0}, [3]int{3, 0, 0}, []string{"ebs-volumes"}},
	{"ec2.amazonaws.com", "DetachVolume", [3]int{376, 0, 0}, [3]int{1, 0, 0}, []string{"ebs-volumes"}},
	{"ec2.amazonaws.com", "DetachNetworkInterface", [3]int{333, 96, 0}, [3]int{}, []string{"vpc"}},
	{"ec2.amazonaws.com", "ModifyNetworkInterfaceAttribute", [3]int{291, 299, 599}, [3]int{}, []string{"vpc"}},
	{"iam.amazonaws.com", "CreateInstanceProfile", [3]int{291, 0, 0}, [3]int{}, nil},
	{"iam.amazonaws.com", "AddRoleToInstanceProfile", [3]int{290, 0, 2804}, [3]int{}, nil},
	{"iam.amazonaws.com", "DeleteInstanceProfile", [3]int{290, 0, 0}, [3]int{}, nil},
	{"iam.amazonaws.com", "RemoveRoleFromInstanceProfile", [3]int{290, 0, 2809}, [3]int{}, nil},
	{"logs.amazonaws.com", "CreateLogGroup", [3]int{275, 0, 0}, [3]int{275, 0, 0}, nil},
	{"ec2.amazonaws.com", "SharedSnapshotVolumeCreated", [3]int{252, 186, 548}, [3]int{}, nil},
	{"ec2.amazonaws.com", "CreateNetworkInterfacePermission", [3]int{192, 200, 198}, [3]int{192, 196, 192}, nil},
	{"glue.amazonaws.com", "StartJobRun", [3]int{180, 0, 0}, [3]int{}, nil},
	{"ec2.amazonaws.com", "DeleteVolume", [3]int{155, 0, 0}, [3]int{}, []string{"ebs-volumes"}},
	{"elasticloadbalancing.amazonaws.com", "RegisterTargets", [3]int{150, 96, 157}, [3]int{}, []string{"elbv2"}},
	{"elasticloadbalancing.amazonaws.com", "DeregisterTargets", [3]int{150, 102, 155}, [3]int{}, []string{"elbv2"}},
	{"elasticloadbalancing.amazonaws.com", "CreateListener", [3]int{140, 0, 0}, [3]int{140, 0, 0}, []string{"elb-listeners", "elbv2"}},
	{"ec2.amazonaws.com", "CreateVolume", [3]int{133, 0, 0}, [3]int{}, []string{"ebs-volumes"}},
	{"ssm.amazonaws.com", "SendCommand", [3]int{0, 567, 0}, [3]int{0, 1, 0}, nil},
	{"ssm.amazonaws.com", "OpenDataChannel", [3]int{0, 479, 0}, [3]int{}, nil},
	{"cognito-idp.amazonaws.com", "Token_POST", [3]int{0, 472, 0}, [3]int{}, nil},
	{"ssm.amazonaws.com", "CreateDataChannel", [3]int{0, 240, 0}, [3]int{}, nil},
	{"ssm.amazonaws.com", "StartSession", [3]int{0, 239, 0}, [3]int{}, nil},
	{"athena.amazonaws.com", "StartQueryExecution", [3]int{0, 237, 149}, [3]int{}, nil},
	{"ec2.amazonaws.com", "DeleteTags", [3]int{0, 94, 273}, [3]int{}, []string{"tagging"}},
	{"ec2.amazonaws.com", "AssignPrivateIpAddresses", [3]int{0, 93, 276}, [3]int{}, nil},
	{"ssm.amazonaws.com", "RegisterManagedInstance", [3]int{0, 93, 274}, [3]int{}, nil},
	{"kms.amazonaws.com", "RetireGrant", [3]int{0, 71, 1109}, [3]int{}, nil},
	{"kms.amazonaws.com", "CreateGrant", [3]int{0, 0, 1112}, [3]int{}, nil},
	{"cognito-idp.amazonaws.com", "AdminInitiateAuth", [3]int{0, 71, 178}, [3]int{0, 0, 12}, nil},
	{"apigateway.amazonaws.com", "CreateDeployment", [3]int{0, 69, 62}, [3]int{0, 55, 47}, []string{"api-gateway", "api-gateway-auth"}},
	{"ec2.amazonaws.com", "TerminateInstances", [3]int{0, 0, 170}, [3]int{}, []string{"ec2"}},
	{"ec2.amazonaws.com", "BidEvictedEvent", [3]int{3, 0, 64}, [3]int{}, nil},
	{"cognito-idp.amazonaws.com", "AdminUserGlobalSignOut", [3]int{0, 0, 47}, [3]int{0, 0, 4}, nil},
	{"sns.amazonaws.com", "CreatePlatformEndpoint", [3]int{0, 4, 27}, [3]int{}, nil},
	{"elasticloadbalancing.amazonaws.com", "ModifyRule", [3]int{2, 7, 8}, [3]int{}, nil},
	{"cloudfront.amazonaws.com", "CreateInvalidation", [3]int{0, 1, 0}, [3]int{}, nil},
	{"backup.amazonaws.com", "AuthorizeRecoveryPointTagging", [3]int{1, 1, 1}, [3]int{}, nil},
	// Rare, but each changes what the load balancer and SNS reads list:
	// a balancer's groups, subnets or address type, a subscription gone.
	{"elasticloadbalancing.amazonaws.com", "SetSecurityGroups", [3]int{}, [3]int{}, []string{"elbv2"}},
	{"elasticloadbalancing.amazonaws.com", "SetSubnets", [3]int{}, [3]int{}, []string{"elbv2"}},
	{"elasticloadbalancing.amazonaws.com", "SetIpAddressType", [3]int{}, [3]int{}, []string{"elbv2"}},
	{"sns.amazonaws.com", "Unsubscribe", [3]int{}, [3]int{}, []string{"sns"}},
}

// Each of the busy real accounts' top write events re-reads only the units
// whose read it changes: instance and interface events the instances and
// the network, tags the tag read, volumes the volume read, target
// registrations the target groups, a listener the listeners, a deployment
// the API. The rest (SSM check-ins and sessions, Config rules' evaluations,
// Glue table updates and job runs, log streams, instance profiles, the
// VPC CNI's addresses and grants, sign-ins, queries, mobile push
// endpoints, listener rules, cache invalidations, Backup's tagging
// permission) re-read nothing. A failed one re-reads nothing either.
func TestTheBusyAccountsTopEventsWakeOnlyWhatTheyChange(t *testing.T) {
	for _, event := range realEvents {
		change := model.Change{Account: productionAccount, Region: testRegion, Service: changes.ServiceForSource(event.source),
			EventSource: event.source, EventName: event.name}
		units := servicesOf(change)
		if changes.IsNotChange(event.source, event.name) {
			units = nil
		}
		if !slices.Equal(units, event.wakes) {
			t.Errorf("%s %s (%v a day) re-reads %v; want %v", event.source, event.name, event.perDay, units, event.wakes)
		}
		change.ErrorCode = "Client.DryRunOperation"
		if failed := servicesOf(change); len(failed) != 0 {
			t.Errorf("%s %s failed re-reads %v; want nothing", event.source, event.name, failed)
		}
	}
}
