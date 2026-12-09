package cost

import (
	"testing"

	"github.com/aws/smithy-go"
)

// A Cost Explorer denial, throttle or rejected token answered in an
// unexpected case is classified as the same thing.
func TestMixedCaseCostErrorsAreClassified(t *testing.T) {
	for code, want := range map[string]string{
		"accessdeniedexception":    CodeDenied,
		"LIMITEXCEEDEDEXCEPTION":   CodeThrottled,
		"dataunavailableexception": CodeDataNotReady,
		"expiredtokenexception":    CodeCredentials,
	} {
		if got := ErrorCode(&smithy.GenericAPIError{Code: code, Message: "m"}); got != want {
			t.Errorf("%s classified as %q; want %q", code, got, want)
		}
	}
}
