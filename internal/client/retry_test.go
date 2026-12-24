package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

type reply struct {
	status     int // 0 drops the connection
	retryAfter string
	body       string
}

// retryServer answers with each reply in turn, then with 200. It returns a
// client whose waits are recorded instead of slept.
func retryServer(t *testing.T, replies ...reply) (c *Client, calls *atomic.Int32, waits *[]time.Duration) {
	t.Helper()
	calls, waits = new(atomic.Int32), new([]time.Duration)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := int(calls.Add(1))
		if n > len(replies) {
			_, _ = w.Write([]byte(`{"id":7}`))
			return
		}
		r := replies[n-1]
		if r.status == 0 {
			panic(http.ErrAbortHandler)
		}
		if r.retryAfter != "" {
			w.Header().Set("Retry-After", r.retryAfter)
		}
		w.WriteHeader(r.status)
		_, _ = w.Write([]byte(r.body))
	}))
	t.Cleanup(srv.Close)
	c = New(srv.URL, "kk_test", "test")
	c.sleep = func(_ context.Context, d time.Duration) error {
		*waits = append(*waits, d)
		return nil
	}
	return c, calls, waits
}

func TestRetries(t *testing.T) {
	get := func(c *Client) error { _, err := c.GetCertificate(context.Background(), 7); return err }
	create := func(c *Client) error { _, err := c.CreateCertificate(context.Background(), "csr"); return err }
	patch := func(c *Client) error { return c.SetAutoRenew(context.Background(), 7, true) }
	revoke := func(c *Client) error { return c.RevokeCertificate(context.Background(), 7) }
	deleteDomain := func(c *Client) error { return c.DeleteDomain(context.Background(), "d1") }

	for _, tt := range []struct {
		name       string
		call       func(*Client) error
		replies    []reply
		wantCalls  int
		wantStatus int // 0 for success, -1 for a connection error
	}{
		{"429 on a read", get, []reply{{429, "20", ""}}, 2, 0},
		{"429 on a write", revoke, []reply{{429, "20", ""}}, 2, 0},
		{"429 past the wait limit", get, []reply{{429, "3593", ""}}, 1, 429},
		{"429 without Retry-After", get, []reply{{429, "", ""}}, 1, 429},
		{"502 then 503 on a read", get, []reply{{502, "", ""}, {503, "", ""}}, 3, 0},
		{"500 on a read that lasts", get, []reply{{500, "", ""}, {500, "", ""}, {500, "", ""}, {500, "", ""}, {500, "", ""}}, 4, 500},
		{"502 on a patch", patch, []reply{{502, "", ""}}, 2, 0},
		{"502 on a certificate request", create, []reply{{502, "", ""}}, 2, 0},
		{"502 on another write", revoke, []reply{{502, "", ""}}, 1, 502},
		{"502 on a delete", deleteDomain, []reply{{502, "", ""}}, 1, 502},
		{"404", get, []reply{{404, "", `{"statusCode":404,"message":"Certificate #7 not found or access denied"}`}}, 1, 404},
		{"404 from a proxy", get, []reply{{404, "", "404 page not found"}}, 2, 0},
		{"401", get, []reply{{401, "", ""}}, 1, 401},
		{"409 on a certificate request", create, []reply{{409, "", ""}}, 2, 0},
		{"409 on another write", revoke, []reply{{409, "", ""}}, 1, 409},
		{"402", create, []reply{{402, "", ""}}, 1, 402},
		{"dropped connection on a read", get, []reply{{0, "", ""}}, 2, 0},
		{"dropped connection on another write", revoke, []reply{{0, "", ""}}, 1, -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c, calls, _ := retryServer(t, tt.replies...)
			// net/http repeats a GET itself when a reused connection drops.
			c.http.Transport = &http.Transport{DisableKeepAlives: true}
			err := tt.call(c)
			if int(calls.Load()) != tt.wantCalls {
				t.Errorf("calls = %d, want %d", calls.Load(), tt.wantCalls)
			}
			var apiErr *APIError
			switch {
			case tt.wantStatus == 0 && err != nil:
				t.Errorf("err = %v, want success", err)
			case tt.wantStatus == -1 && (err == nil || errors.As(err, &apiErr)):
				t.Errorf("err = %v, want a connection error", err)
			case tt.wantStatus > 0 && (!errors.As(err, &apiErr) || apiErr.StatusCode != tt.wantStatus):
				t.Errorf("err = %v, want status %d", err, tt.wantStatus)
			}
		})
	}
}

func TestRetryWaits(t *testing.T) {
	c, _, waits := retryServer(t, reply{429, "20", ""}, reply{502, "", ""}, reply{502, "", ""})
	if _, err := c.GetCertificate(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	// Retry-After, then the backoff for attempts 2 and 3, each plus jitter.
	for i, want := range []time.Duration{20 * time.Second, 2 * time.Second, 4 * time.Second} {
		if got := (*waits)[i]; got < want || got >= want+time.Second {
			t.Errorf("wait %d = %s, want %s to %s", i+1, got, want, want+time.Second)
		}
	}
}

func TestRetryStopsAtDeadline(t *testing.T) {
	c, calls, waits := retryServer(t, reply{429, "20", ""})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := c.GetCertificate(ctx, 7)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != 429 {
		t.Errorf("err = %v, want the 429", err)
	}
	if calls.Load() != 1 || len(*waits) != 0 {
		t.Errorf("calls = %d, waits = %v, want one call and no wait", calls.Load(), *waits)
	}
}

func TestSleepStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleep(ctx, time.Minute); !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}
