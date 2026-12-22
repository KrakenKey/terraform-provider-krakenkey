package client

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"time"
)

const (
	maxAttempts = 4

	// Longest Retry-After the client waits for. The per-minute limits fit in
	// it. The hourly ones (issuance, domain verification) and the lockout
	// after failed API key attempts don't: those fail at once with the time
	// to try again, instead of leaving an apply hanging.
	maxRetryAfter = 90 * time.Second
)

// sleepFunc waits for d or until ctx is done. Tests replace it.
type sleepFunc func(ctx context.Context, d time.Duration) error

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// retryDelay says whether to repeat a request that failed with err on the
// given attempt (from 1), and how long to wait first.
//
// A 429 was refused before anything happened, so any request can be repeated
// once Retry-After has passed. A 5xx or a connection error leaves it open
// whether the request was carried out, so only repeatable requests are sent
// again.
func retryDelay(err error, repeatable bool, attempt int) (time.Duration, bool) {
	if attempt >= maxAttempts {
		return 0, false
	}
	// Up to a second, so that resources handled in parallel spread out.
	jitter := rand.N(time.Second)
	backoff := time.Second << (attempt - 1)

	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.StatusCode {
		case http.StatusTooManyRequests:
			if apiErr.RetryAfter <= 0 || apiErr.RetryAfter > maxRetryAfter {
				return 0, false
			}
			return apiErr.RetryAfter + jitter, true
		case http.StatusInternalServerError, http.StatusBadGateway,
			http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			return backoff + jitter, repeatable
		}
		return 0, false
	}
	var transportErr *transportError
	if errors.As(err, &transportErr) {
		return backoff + jitter, repeatable
	}
	return 0, false
}

// transportError is a request that got no complete response.
type transportError struct{ err error }

func (e *transportError) Error() string { return e.err.Error() }
func (e *transportError) Unwrap() error { return e.err }
