package settings

import (
	"errors"
	"testing"

	"github.com/aws/smithy-go"

	"github.com/VersusControl/versus-incident/pkg/awsauth"
)

// A Region listing refused or throttled in an unexpected case is still a
// denial or a throttle, not a network failure.
func TestMixedCaseRegionListingErrorsAreClassified(t *testing.T) {
	for code, want := range map[string]error{
		"accessdeniedexception":   awsauth.ErrTrustDenied,
		"THROTTLING":              awsauth.ErrThrottled,
		"regiondisabledexception": awsauth.ErrRegionDisabled,
	} {
		if got := typedAWSError(&smithy.GenericAPIError{Code: code, Message: "m"}); !errors.Is(got, want) {
			t.Errorf("%s classified as %v; want %v", code, got, want)
		}
	}
}
