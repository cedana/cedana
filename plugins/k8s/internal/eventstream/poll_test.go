package eventstream

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"
)

// A result outlives the spoke being away (connection errors, 5xx), but a 4xx other than 429 ends
// the retries, and so does the deadline.
func TestRetryReport(t *testing.T) {
	reportRetryFirst, reportRetryMax = time.Millisecond, 2*time.Millisecond
	ctx := context.Background()
	down := errors.New("connection refused")
	for name, c := range map[string]struct {
		errs  []error
		tries int
		ok    bool
	}{
		"spoke restart":   {[]error{down, down, &httpError{http.StatusServiceUnavailable, "503"}, nil}, 4, true},
		"rate limited":    {[]error{&httpError{http.StatusTooManyRequests, "429"}, nil}, 2, true},
		"bad request":     {[]error{&httpError{http.StatusBadRequest, "400"}, nil}, 1, false},
		"down past limit": {nil, -1, false},
	} {
		reportRetryFor = time.Minute
		if c.tries < 0 {
			reportRetryFor = 20 * time.Millisecond
		}
		tries := 0
		err := retryReport(ctx, func() error {
			tries++
			if tries <= len(c.errs) {
				return c.errs[tries-1]
			}
			return down
		})
		if (err == nil) != c.ok || (c.tries >= 0 && tries != c.tries) {
			t.Errorf("%s: %d tries, err %v", name, tries, err)
		}
	}
}
