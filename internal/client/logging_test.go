package client

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflogtest"
)

func TestLogging(t *testing.T) {
	const (
		apiKey  = "kk_0123456789abcdef"
		csr     = "-----BEGIN CERTIFICATE REQUEST-----\nQ1NSU0VDUkVU\n-----END CERTIFICATE REQUEST-----\n"
		hookURL = "https://hooks.slack.com/services/T000/B000/hooksecret"
	)
	answers := []struct {
		status int
		body   string
	}{
		{503, `{"statusCode":503,"message":"Service Unavailable"}`},
		{201, `{"id":7,"status":"pending"}`},
		{200, `{"id":7,"status":"issued","rawCsr":"-----BEGIN CERTIFICATE REQUEST-----\nQ1NSU0VDUkVU\n-----END CERTIFICATE REQUEST-----",` +
			`"crtPem":"-----BEGIN CERTIFICATE-----\nTEVBRlNFQ1JFVA\n-----END CERTIFICATE-----","chainPem":"CHAINSECRET","parsedCsr":{"publicKey":{"n":"MODULUSSECRET"}},"newField":"NEWSECRET"}`},
		{201, `{"id":"c1","type":"webhook","secret":"whsec_SIGNINGSECRET"}`},
		// The API doesn't repeat credentials in messages; if it ever does, they are masked.
		{400, `{"statusCode":400,"message":"bad key ` + apiKey + ` or kk_other0123 for ` + hookURL + ` with -----BEGIN PRIVATE KEY-----\nS0VZU0VDUkVU\n-----END PRIVATE KEY-----"}`},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(answers[0].status)
		_, _ = w.Write([]byte(answers[0].body))
		answers = answers[1:]
	}))
	defer srv.Close()

	var out bytes.Buffer
	ctx := tflogtest.RootLogger(context.Background(), &out)
	c := New(srv.URL, apiKey, "test")
	c.sleep = func(context.Context, time.Duration) error { return nil }
	if _, err := c.CreateCertificate(ctx, csr); err != nil {
		t.Fatal(err)
	}
	if _, err := c.GetCertificate(ctx, 7); err != nil {
		t.Fatal(err)
	}
	in := CreateAlertChannelRequest{Type: "webhook", Name: "ops", URL: hookURL}
	if _, err := c.CreateAlertChannel(ctx, in); err != nil {
		t.Fatal(err)
	}
	if _, err := c.CreateAlertChannel(ctx, in); err == nil {
		t.Fatal("want the 400")
	}

	log := out.String()
	for _, secret := range []string{
		apiKey, "kk_other", "Bearer", "Q1NSU0VDUkVU", "TEVBRlNFQ1JFVA", "CHAINSECRET", "MODULUSSECRET", "NEWSECRET",
		"hooksecret", "SIGNINGSECRET", "S0VZU0VDUkVU",
	} {
		if strings.Contains(log, secret) {
			t.Errorf("the log contains %q", secret)
		}
	}
	for _, want := range []string{
		`"@level":"debug"`, `"@level":"trace"`, `"@level":"warn"`, "Retrying a KrakenKey API request",
		`"status":503`, `"path":"/certs/tls/7"`, `\"status\":\"issued\"`, `\"name\":\"ops\"`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log does not contain %s", want)
		}
	}
	if t.Failed() {
		t.Log(log)
	}
}

func TestLoggableBody(t *testing.T) {
	for body, want := range map[string]string{
		`"kk_secret"`:                 "(omitted)",
		`not json`:                    "(8 bytes, not JSON)",
		`[{"id":1,"x":{"id":2}}]`:     `[{"id":1,"x":"(omitted)"}]`,
		strings.Repeat(" ", 64<<10+1): "(65537 bytes)",
	} {
		if got := loggableBody([]byte(body)); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
}
