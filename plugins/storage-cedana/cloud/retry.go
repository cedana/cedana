package cloud

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"time"

	"github.com/cedana/cedana/pkg/door"
)

var (
	// For the storage API, through the node's door: small answers, soon.
	apiClient = &http.Client{Transport: door.Transport, Timeout: 30 * time.Second}
	// For the data itself, which takes as long as it takes once it flows; an answer that does
	// not start is a stuck connection.
	dataClient = &http.Client{Transport: func() http.RoundTripper {
		t := http.DefaultTransport.(*http.Transport).Clone()
		t.ResponseHeaderTimeout = 2 * time.Minute
		return t
	}()}
)

// How long the first retry waits; each after waits twice as long.
var retryWait = time.Second

// How many times a request that failed on the way, or that its server could not serve then, is
// sent in all.
const attempts = 4

// transient is a failure that sending again may get past.
type transient struct{ error }

func (t transient) Unwrap() error { return t.error }

// failed is the error of a response: transient when its server was busy or failing, and
// fs.ErrNotExist when the file is not there.
func failed(resp *http.Response, err error) error {
	switch {
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return transient{err}
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w: %w", fs.ErrNotExist, err)
	}
	return err
}

// retry calls send until it succeeds, fails for good, or has been called attempts times, waiting
// longer each time.
func retry(ctx context.Context, send func() error) (err error) {
	wait := retryWait
	for attempt := 1; ; attempt++ {
		if err = send(); attempt == attempts || !errors.As(err, new(transient)) {
			return err
		}
		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(wait/2 + rand.N(wait/2)):
		}
		wait *= 2
	}
}
