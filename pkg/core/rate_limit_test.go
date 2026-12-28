package core

import (
	"errors"
	"net/http"
	"testing"
)

// A failure that is marked as unclear reads and unwraps as before. Only a server
// that failed is marked by its status.
func TestRateLimited_MarksWhatIsUnclear(t *testing.T) {
	cause := errors.New("the service answered: no")
	marked := &UnclearError{Err: cause}
	if marked.Error() != cause.Error() || !errors.Is(marked, cause) {
		t.Errorf("the marked error is %q", marked)
	}
	for status, want := range map[int]bool{http.StatusBadRequest: false, http.StatusTooManyRequests: false, http.StatusInternalServerError: true, http.StatusGatewayTimeout: true} {
		err := RateLimited(&http.Response{StatusCode: status}, cause)
		var unclear *UnclearError
		var limited *RateLimitError
		if errors.As(err, &unclear) != want || errors.As(err, &limited) != (status == http.StatusTooManyRequests) || err.Error() != cause.Error() || !errors.Is(err, cause) {
			t.Errorf("status %d gives %T %q", status, err, err)
		}
	}
}
