package probe

import (
	"testing"

	"github.com/aws/smithy-go"
)

// A probe refused, throttled or not on the plan in an unexpected case is
// classified as the same thing.
func TestMixedCaseProbeErrorsAreClassified(t *testing.T) {
	for code, want := range map[string]string{
		"unauthorizedoperation":         CodeDenied,
		"ThrottlingException":           CodeThrottled,
		"throttlingexception":           CodeThrottled,
		"SUBSCRIPTIONREQUIREDEXCEPTION": CodeNotOnPlan,
	} {
		if _, got, _ := classify(&smithy.GenericAPIError{Code: code, Message: "m"}); got != want {
			t.Errorf("%s classified as %q; want %q", code, got, want)
		}
	}
}
