package fakeaws

import (
	"os"
	"strings"
	"time"
)

// Opt-in estate variants for a clean, fully read estate (for example a
// browser stack whose screenshots show every source read). Unset, the
// estate keeps its denied reads and has no change history of its own.
const (
	// EnvEstateAllReadable=1 grants every read the estate otherwise denies:
	// function URL configurations in every account, and the hub's credential
	// report (present, and generating one is allowed).
	EnvEstateAllReadable = "FAKEAWS_ESTATE_ALL_READABLE"
	// EnvEstatePeopleChanges=1 adds a few console changes by people to
	// exposure and identity resources within the last day.
	EnvEstatePeopleChanges = "FAKEAWS_ESTATE_PEOPLE_CHANGES"
	// EnvEstateFewerCritical=1 leaves out three critical findings: the
	// hub's SSH group opens port 22 only in its home Region, the shared
	// services root user has no access key, and no key is pending deletion.
	EnvEstateFewerCritical = "FAKEAWS_ESTATE_FEWER_CRITICAL"
)

func envOn(name string) bool {
	value := strings.TrimSpace(os.Getenv(name))
	return value == "1" || strings.EqualFold(value, "true")
}

func estateAllReadable() bool { return envOn(EnvEstateAllReadable) }

func estateFewerCritical() bool { return envOn(EnvEstateFewerCritical) }

// estatePeopleTrail is the change history EnvEstatePeopleChanges adds for
// one account and Region: IAM writes in the global Region, the rest in the
// home Region.
func estatePeopleTrail(call estateCall) []trailEvent {
	if !envOn(EnvEstatePeopleChanges) {
		return nil
	}
	at := func(ago time.Duration) time.Time { return call.now.Add(-ago).Truncate(time.Second) }
	sso := func(permissionSet, person string) map[string]any {
		return assumedRole(call.account, "AWSReservedSSO_"+permissionSet+"_0123456789abcdef", person)
	}
	user := func(name string) map[string]any {
		return map[string]any{"type": "IAMUser", "arn": "arn:aws:iam::" + call.account + ":user/" + name, "userName": name}
	}
	const console = "AWS Internal"
	var events []trailEvent
	switch {
	case call.account == EstateHub && call.region == EstateHomeRegion:
		events = append(events, trailEvent{id: "00000000-0000-0000-0000-0000000000e1", name: "AuthorizeSecurityGroupIngress", source: "ec2.amazonaws.com",
			at: at(2*time.Hour + 14*time.Minute), resources: []string{WorldAdminGroup},
			document: map[string]any{"userIdentity": sso("NetworkAdmin", "priya.natarajan"), "userAgent": console,
				"requestParameters": map[string]any{"groupId": WorldAdminGroup, "ipPermissions": map[string]any{"items": []any{map[string]any{
					"ipProtocol": "tcp", "fromPort": 22, "toPort": 22, "ipRanges": map[string]any{"items": []any{map[string]any{"cidrIp": "0.0.0.0/0"}}}}}}}}})
	case call.account == EstateData && call.region == EstateHomeRegion:
		events = append(events, trailEvent{id: "00000000-0000-0000-0000-0000000000e2", name: "PutBucketPolicy", source: "s3.amazonaws.com",
			at: at(5*time.Hour + 41*time.Minute), resources: []string{EstatePublicBucket},
			document: map[string]any{"userIdentity": sso("DataEngineer", "tomas.berg"), "userAgent": "[S3Console/0.4]",
				"requestParameters": map[string]any{"bucketName": EstatePublicBucket}}})
	case call.account == EstateShared && call.region == EstateGlobalRegion:
		events = append(events, trailEvent{id: "00000000-0000-0000-0000-0000000000e3", name: "UpdateAssumeRolePolicy", source: "iam.amazonaws.com",
			at: at(47 * time.Minute), resources: []string{"ci-runner"},
			document: map[string]any{"userIdentity": sso("PlatformAdmin", "dana.okafor"), "userAgent": console,
				"requestParameters": map[string]any{"roleName": "ci-runner"}}})
	case call.account == EstateWorkloads && call.region == EstateGlobalRegion:
		events = append(events, trailEvent{id: "00000000-0000-0000-0000-0000000000e4", name: "CreateAccessKey", source: "iam.amazonaws.com",
			at: at(9*time.Hour + 5*time.Minute), resources: []string{"svc-reporting"},
			document: map[string]any{"userIdentity": user("ops-admin"), "userAgent": console,
				"requestParameters": map[string]any{"userName": "svc-reporting"}}})
	}
	return events
}
