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
	"time"
)

const DefaultAPIURL = "https://api.krakenkey.io"

// Certificate statuses returned by the API.
const (
	StatusPending  = "pending"
	StatusIssuing  = "issuing"
	StatusIssued   = "issued"
	StatusFailed   = "failed"
	StatusRenewing = "renewing"
	StatusRevoking = "revoking"
	StatusRevoked  = "revoked"
)

type Client struct {
	baseURL   string
	apiKey    string
	userAgent string
	http      *http.Client
	sleep     sleepFunc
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
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("KrakenKey API returned %d: %s", e.StatusCode, e.Message)
	if e.StatusCode == http.StatusTooManyRequests && e.RetryAfter > 0 {
		msg += fmt.Sprintf(" (rate limited; try again in %s)", e.RetryAfter.Round(time.Minute).String())
	}
	return msg
}

// IsNotFound reports whether err is a 404 from the API.
func IsNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound
}

type Certificate struct {
	ID            int        `json:"id"`
	Status        string     `json:"status"`
	RawCSR        string     `json:"rawCsr"`
	CrtPEM        *string    `json:"crtPem"`
	ChainPEM      *string    `json:"chainPem"`
	ExpiresAt     *time.Time `json:"expiresAt"`
	AutoRenew     bool       `json:"autoRenew"`
	RenewalCount  int        `json:"renewalCount"`
	FailureReason *string    `json:"failureReason"`
}

type Chain struct {
	ChainPEM     string `json:"chainPem"`
	FullChainPEM string `json:"fullChainPem"`
}

type createResponse struct {
	ID     int    `json:"id"`
	Status string `json:"status"`
}

// CreateCertificate submits a CSR. The API returns the existing certificate
// for a repeat of the same CSR within 15 minutes, so retrying is safe.
func (c *Client) CreateCertificate(ctx context.Context, csrPEM string) (int, error) {
	var out createResponse
	if err := c.doRepeatable(ctx, http.MethodPost, "/certs/tls", map[string]string{"csrPem": csrPEM}, &out); err != nil {
		return 0, err
	}
	return out.ID, nil
}

func (c *Client) GetCertificate(ctx context.Context, id int) (*Certificate, error) {
	var out Certificate
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/certs/tls/%d", id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetChain(ctx context.Context, id int) (*Chain, error) {
	var out Chain
	if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/certs/tls/%d/chain", id), nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) SetAutoRenew(ctx context.Context, id int, autoRenew bool) error {
	return c.do(ctx, http.MethodPatch, fmt.Sprintf("/certs/tls/%d", id), map[string]bool{"autoRenew": autoRenew}, nil)
}

func (c *Client) RevokeCertificate(ctx context.Context, id int) error {
	return c.do(ctx, http.MethodPost, fmt.Sprintf("/certs/tls/%d/revoke", id), map[string]any{}, nil)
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
		if c.sleep(ctx, delay) != nil {
			return err
		}
	}
}

func (c *Client) sendOnce(ctx context.Context, method, path string, body []byte, out any) error {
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

	resp, err := c.http.Do(req)
	if err != nil {
		return &transportError{err}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return &transportError{err}
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		apiErr := &APIError{StatusCode: resp.StatusCode, Message: errorMessage(data, resp.Status)}
		addErrorDetails(apiErr, data)
		if secs, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && secs > 0 {
			apiErr.RetryAfter = time.Duration(secs) * time.Second
		}
		return apiErr
	}
	if out == nil || len(data) == 0 {
		return nil
	}
	return json.Unmarshal(data, out)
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
