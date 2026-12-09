package awsauth

import (
	"errors"
	"testing"

	"github.com/aws/smithy-go"
)

// AWS spells some error codes in more than one case. A throttle, a denial,
// a rejected key or a missing endpoint answered in another case is
// classified as the same thing.
func TestMixedCaseErrorCodesAreClassified(t *testing.T) {
	for code, want := range map[string]error{
		"throttlingexception": ErrThrottled,
		"ACCESSDENIED":        ErrTrustDenied,
		"expiredtoken":        ErrNoServerIdentity,
		"regiondisabled":      ErrRegionDisabled,
	} {
		if got := classifyAPIError(&smithy.GenericAPIError{Code: code, Message: "m"}); !errors.Is(got, want) {
			t.Errorf("%s classified as %v; want %v", code, got, want)
		}
	}
	if !ServiceNotInRegion(&smithy.GenericAPIError{Code: "unsupportedapiendpointexception", Message: "m"}) {
		t.Error("an unsupported endpoint answered in lower case was not taken for a service missing from the Region")
	}
	if KnownCode("InvalidNetworkInterfaceID.Malformed") != "InvalidNetworkInterfaceId.Malformed" || KnownCode("SomethingElse") != "SomethingElse" {
		t.Error("KnownCode does not map a known code to its spelling, or changes an unknown one")
	}
}
