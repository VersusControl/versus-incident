package core

import (
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// RateLimitError says that a service took too many messages and wants a pause.
// After is how long, zero when the service did not say.
type RateLimitError struct {
	After time.Duration
	Err   error
}

func (e *RateLimitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "it takes no more messages at the moment"
}

func (e *RateLimitError) Unwrap() error { return e.Err }

// UnclearError is a failure after which the service may have the message all the
// same, such as an error of a proxy that did not wait for its answer.
type UnclearError struct{ Err error }

func (e *UnclearError) Error() string { return e.Err.Error() }
func (e *UnclearError) Unwrap() error { return e.Err }

// RateLimited wraps err in a RateLimitError when resp is a 429, with the time
// of its Retry-After header, and in an UnclearError when the server failed. Any
// other err is returned as it is.
func RateLimited(resp *http.Response, err error) error {
	if err == nil || resp == nil {
		return err
	}
	if resp.StatusCode >= http.StatusInternalServerError {
		return &UnclearError{err}
	}
	if resp.StatusCode != http.StatusTooManyRequests {
		return err
	}
	return &RateLimitError{After: retryAfter(resp.Header.Get("Retry-After"), time.Now()), Err: err}
}

// retryAfter reads both forms of the header: seconds and a date.
func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds > 0 && seconds < 1e6 {
		return time.Duration(seconds * float64(time.Second))
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at.Sub(now)
	}
	return 0
}

// RateLimitedFor is a RateLimitError for a service that names the pause in
// seconds in its answer.
func RateLimitedFor(seconds float64, format string, args ...any) error {
	after := time.Duration(0)
	if seconds > 0 && seconds < 1e6 {
		after = time.Duration(seconds * float64(time.Second))
	}
	return &RateLimitError{After: after, Err: fmt.Errorf(format, args...)}
}
