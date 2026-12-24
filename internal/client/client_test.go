package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAPIErrorMessages(t *testing.T) {
	cases := []struct {
		name   string
		status int
		header string
		body   string
		want   string
	}{
		{"string message", 402, "", `{"statusCode":402,"message":"Total active certificate limit reached"}`,
			"KrakenKey API returned 402: Total active certificate limit reached"},
		{"validation array", 400, "", `{"statusCode":400,"message":["csrPem must be a string","csrPem should not be empty"]}`,
			"returned 400: csrPem must be a string; csrPem should not be empty"},
		{"rate limited", 429, "3593", `{"statusCode":429,"message":"ThrottlerException: Too Many Requests"}`,
			"(rate limited; try again in 1h0m0s)"},
		{"rate limited for seconds", 429, "20", `{"statusCode":429,"message":"ThrottlerException: Too Many Requests"}`,
			"(rate limited; try again in 20s)"},
		{"rejected key", 401, "", `{"statusCode":401,"message":"Unauthorized"}`, "Check api_key or KK_API_KEY"},
		{"proxy 404", 404, "", "404 page not found\n", "api_url is wrong"},
		{"no JSON body", 502, "", `bad gateway`, "returned 502: 502 Bad Gateway"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.header != "" {
					w.Header().Set("Retry-After", tc.header)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := New(srv.URL, "kk_test", "test")
			c.sleep = func(context.Context, time.Duration) error { return nil }
			_, err := c.CreateCertificate(context.Background(), "csr")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestIsNotFound(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       bool
	}{
		{"missing resource", `{"statusCode":404,"message":"Certificate #7 not found or access denied"}`, true},
		{"unknown path", `{"statusCode":404,"message":"Cannot GET /v1/certs/tls/7"}`, false},
		{"proxy", "404 page not found", false},
		{"other JSON", `{"error":"no such app"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(404)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := New(srv.URL, "kk_test", "test")
			c.sleep = func(context.Context, time.Duration) error { return nil }
			if _, err := c.GetCertificate(context.Background(), 7); err == nil || IsNotFound(err) != tc.want {
				t.Fatalf("IsNotFound(%v) = %t, want %t", err, IsNotFound(err), tc.want)
			}
		})
	}
}

func TestNotTheAPI(t *testing.T) {
	for _, body := range []string{"<!doctype html><title>Sign in</title>", ""} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(body))
		}))
		defer srv.Close()
		// An empty answer must not read as an empty list of channels, or the
		// channel would leave the state.
		_, err := New(srv.URL, "kk_test", "test").GetAlertChannel(context.Background(), "id")
		if err == nil || IsNotFound(err) || !strings.Contains(err.Error(), "check api_url") {
			t.Errorf("body %q: got %v, want an error about api_url", body, err)
		}
	}
}

// A plan refreshes many resources at once. With a bad key only one request may
// reach the API: ten lock the IP address out.
func TestRejectedKeyIsSentOnce(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"statusCode":401,"message":"Unauthorized"}`))
	}))
	defer srv.Close()
	c := New(srv.URL, "kk_wrong", "test")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			_, err := c.GetCertificate(context.Background(), i)
			var apiErr *APIError
			if !errors.As(err, &apiErr) || apiErr.StatusCode != 401 {
				t.Errorf("got %v, want a 401", err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Errorf("%d requests were sent, want 1", calls.Load())
	}
}

func TestCertificateNames(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		want       []string
	}{
		{"CN and SANs", `{"requestedNames":["old.example.com"],"parsedCsr":{
			"subject":[{"name":"organizationName","shortName":"O","value":"Example"},{"name":"commonName","shortName":"CN","value":"Example.com"}],
			"extensions":[{"name":"subjectAltName","altNames":[{"type":2,"value":"example.com"},{"type":2,"value":"*.example.com"},{"type":7,"value":"192.0.2.1"}]}]}}`,
			[]string{"example.com", "*.example.com"}},
		{"waiting for a CSR", `{"requestedNames":["example.com","www.example.com"],"parsedCsr":null}`, []string{"example.com", "www.example.com"}},
		{"neither", `{}`, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cert Certificate
			if err := json.Unmarshal([]byte(tc.body), &cert); err != nil {
				t.Fatal(err)
			}
			if got := cert.Names(); !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
