// Package client is a small client for the parts of the KrakenKey API the
// provider uses.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

const DefaultAPIURL = "https://api.krakenkey.io"

// maxResponseSize has room for the certificate list of a large account, at
// roughly 10 KB a certificate.
const maxResponseSize = 64 << 20

type Client struct {
	baseURL   string
	apiKey    string
	userAgent string
	http      *http.Client
	sleep     sleepFunc

	// firstRequest makes the first request run alone, and rejected holds its
	// 401. See sendOnce.
	firstRequest sync.Once
	rejected     atomic.Pointer[APIError]
}

func New(baseURL, apiKey, userAgent string) *Client {
	if baseURL == "" {
		baseURL = DefaultAPIURL
	}
	return &Client{
		baseURL:   strings.TrimRight(baseURL, "/"),
		apiKey:    apiKey,
		userAgent: userAgent,
		http:      &http.Client{Timeout: 30 * time.Second},
		sleep:     sleep,
	}
}

// APIError is a non-2xx response. Message comes from the API's standard error body.
type APIError struct {
	StatusCode int
	Message    string
	// RetryAfter is set from the Retry-After header on 429 responses.
	RetryAfter time.Duration
	// notFromAPI marks a 404 that says nothing about the resource. See
	// isResourceNotFound.
	notFromAPI bool
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("KrakenKey API returned %d: %s", e.StatusCode, e.Message)
	switch {
	case e.StatusCode == http.StatusTooManyRequests && e.RetryAfter > 0:
		wait := e.RetryAfter
		if wait > time.Minute {
			// Up to the next full minute, so nobody comes back too early.
			wait = (wait + time.Minute - 1).Truncate(time.Minute)
		}
		msg += fmt.Sprintf(" (rate limited; try again in %s)", wait)
	case e.StatusCode == http.StatusUnauthorized:
		msg += " (KrakenKey did not accept the API key: it is wrong, expired or revoked. Check api_key or KK_API_KEY)"
	case e.notFromAPI:
		msg += " (this answer is not about the resource: the API may be restarting, or api_url is wrong)"
	}
	return msg
}

// IsNotFound reports whether the API said that the resource does not exist. A
// 404 from a proxy, or for a path the API does not have, is not that:
// resources leave the Terraform state on it.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && !apiErr.notFromAPI
}

// IsTransient reports whether err is a server or connection error that may
// clear on its own.
func IsTransient(err error) bool {
	var transportErr *transportError
	if errors.As(err, &transportErr) {
		return true
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return apiErr.notFromAPI
}

// do sends a request and retries it as described at retryDelay. GET and PATCH
// give the same result when repeated. DELETE isn't repeated after an unclear
// failure: the second one would answer 404 for a delete that worked.
func (c *Client) do(ctx context.Context, method, path string, body, out any) error {
	return c.send(ctx, method, path, body, out, method == http.MethodGet || method == http.MethodPatch)
}

// doRepeatable is do for a POST that the API answers the same way twice.
func (c *Client) doRepeatable(ctx context.Context, method, path string, body, out any) error {
	return c.send(ctx, method, path, body, out, true)
}

func (c *Client) send(ctx context.Context, method, path string, body, out any, repeatable bool) error {
	var buf []byte
	if body != nil {
		var err error
		if buf, err = json.Marshal(body); err != nil {
			return err
		}
	}
	ctx = maskSecrets(ctx, c.apiKey)
	for attempt := 1; ; attempt++ {
		err := c.sendOnce(ctx, method, path, buf, out)
		if err == nil || ctx.Err() != nil {
			return err
		}
		delay, ok := retryDelay(err, repeatable, attempt)
		if !ok {
			return err
		}
		// No point in waiting past the deadline: report the API's error now.
		if deadline, set := ctx.Deadline(); set && time.Until(deadline) <= delay {
			return err
		}
		tflog.Warn(ctx, "Retrying a KrakenKey API request", map[string]any{
			"method": method, "path": path, "attempt": attempt, "wait": delay.String(), "error": err.Error(),
		})
		if c.sleep(ctx, delay) != nil {
			return err
		}
	}
}

// sendOnce sends a request, unless the API has already rejected the API key.
//
// Ten rejected keys within 15 minutes lock the caller's IP address out, and
// Terraform refreshes ten resources at a time, so one plan with a bad key could
// do that. The first request therefore runs alone, and after a 401 no other
// request is sent.
func (c *Client) sendOnce(ctx context.Context, method, path string, body []byte, out any) error {
	var err error
	first := false
	c.firstRequest.Do(func() {
		first = true
		err = c.roundTrip(ctx, method, path, body, out)
	})
	if first {
		return err
	}
	if rejected := c.rejected.Load(); rejected != nil {
		return rejected
	}
	return c.roundTrip(ctx, method, path, body, out)
}

func (c *Client) roundTrip(ctx context.Context, method, path string, body []byte, out any) error {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.userAgent != "" {
		req.Header.Set("User-Agent", c.userAgent)
	}

	fields := map[string]any{"method": method, "path": path}
	tflog.Debug(ctx, "Sending a KrakenKey API request", fields)
	traceBody(ctx, "KrakenKey API request body", fields, body)
	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return &transportError{err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseSize+1))
	if err != nil {
		return &transportError{err}
	}
	tflog.Debug(ctx, "Received a KrakenKey API response", map[string]any{
		"method": method, "path": path, "status": resp.StatusCode, "duration_ms": time.Since(start).Milliseconds(),
	})
	traceBody(ctx, "KrakenKey API response body", fields, data)

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		apiErr := &APIError{
			StatusCode: resp.StatusCode,
			Message:    errorMessage(data, resp.Status),
			notFromAPI: resp.StatusCode == http.StatusNotFound && !isResourceNotFound(data),
		}
		addErrorDetails(apiErr, data)
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
			apiErr.RetryAfter = time.Duration(secs) * time.Second
		}
		if resp.StatusCode == http.StatusUnauthorized {
			c.rejected.Store(apiErr)
		}
		return apiErr
	}
	if out == nil {
		return nil
	}
	if len(data) > maxResponseSize {
		return fmt.Errorf("the response to %s %s is larger than %d MiB", method, path, maxResponseSize>>20)
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("the response to %s %s is not from the KrakenKey API, check api_url: %w", method, path, err)
	}
	return nil
}

// isResourceNotFound tells the API's 404 for a missing resource from a
// proxy's 404 (sent for example while the API restarts) and from the API's
// answer to an unknown path (after a mistake in api_url).
func isResourceNotFound(data []byte) bool {
	var body struct {
		StatusCode int             `json:"statusCode"`
		Message    json.RawMessage `json:"message"`
	}
	if json.Unmarshal(data, &body) != nil || body.StatusCode != http.StatusNotFound {
		return false
	}
	return !strings.HasPrefix(string(body.Message), `"Cannot `)
}

// errorMessage pulls "message" out of the API error body. Validation errors
// return it as an array of strings.
func errorMessage(data []byte, fallback string) string {
	var body struct {
		Message json.RawMessage `json:"message"`
	}
	if json.Unmarshal(data, &body) != nil || len(body.Message) == 0 {
		return fallback
	}
	var one string
	if json.Unmarshal(body.Message, &one) == nil {
		return one
	}
	var many []string
	if json.Unmarshal(body.Message, &many) == nil {
		return strings.Join(many, "; ")
	}
	return fallback
}
