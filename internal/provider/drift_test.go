package provider

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

func planAction(address string, action plancheck.ResourceActionType) resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectResourceAction(address, action)}}
}

var planEmpty = resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}

// fakeAccount serves every fake API on one URL.
type fakeAccount struct {
	certs     *fakeAPI
	domains   *fakeDomainAPI
	endpoints *fakeEndpointAPI
	channels  *fakeChannelAPI
	// fault, if set, answers every request instead.
	fault atomic.Pointer[http.HandlerFunc]
	// calls counts requests.
	calls atomic.Int32
}

func newFakeAccount(t *testing.T) (*fakeAccount, *httptest.Server) {
	a := &fakeAccount{}
	a.certs, _ = newFakeAPI(t)
	a.domains, _ = newFakeDomainAPI(t)
	a.endpoints, _ = newFakeEndpointAPI(t)
	a.channels, _ = newFakeChannelAPI(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/certs/", a.certs.serve)
	for _, p := range []string{"/domains", "/domains/"} {
		mux.HandleFunc(p, a.domains.serve)
	}
	for _, p := range []string{"/endpoints", "/endpoints/"} {
		mux.HandleFunc(p, a.endpoints.serve)
	}
	mux.HandleFunc("/notifications/", a.channels.serve)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.calls.Add(1)
		if fault := a.fault.Load(); fault != nil {
			(*fault)(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return a, srv
}

func (a *fakeAccount) failWith(status int, header http.Header, body string) {
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		for k, v := range header {
			w.Header()[k] = v
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
	a.fault.Store(&h)
}

const accountHookURL = "https://hooks.example.com/services/HOOKSECRET"

// accountConfig has one of every resource.
func accountConfig(url string) string {
	return domainConfig(url, "example.com", "", true, "") + `
resource "krakenkey_certificate" "test" {
  csr_pem = "-----BEGIN CERTIFICATE REQUEST-----\nQ1NSU0VDUkVU\n-----END CERTIFICATE REQUEST-----\n"
}

resource "krakenkey_endpoint" "test" {
  host = "example.com"
}

resource "krakenkey_endpoint_region" "test" {
  endpoint_id = krakenkey_endpoint.test.id
  region      = "us-east-1"
}

resource "krakenkey_alert_channel" "test" {
  type           = "webhook"
  name           = "ops"
  url_wo         = "` + accountHookURL + `"
  url_wo_version = 1
}
`
}

// An error on refresh is an error, never a reason to drop something from state.
func TestRefreshErrorsKeepState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		header http.Header
		body   string
		want   string
		// calls is the exact number of requests allowed, 0 for any.
		calls int32
	}{
		{"rejected key", 401, nil, `{"statusCode":401,"message":"Unauthorized"}`, `returned\s+401`, 1},
		{"missing scope", 403, nil, `{"statusCode":403,"message":"This API key needs the certs:read scope for this request."}`, `certs:read\s+scope`, 0},
		{"locked out", 429, http.Header{"Retry-After": {"900"}}, `{"statusCode":429,"message":"Too many failed API key attempts"}`, `try\s+again\s+in\s+15m0s`, 0},
		{"API down", 503, nil, `{"statusCode":503,"message":"Service Unavailable"}`, `returned\s+503`, 0},
		{"proxy without a backend", 404, nil, "404 page not found\n", `the\s+API\s+may\s+be\s+restarting`, 0},
		{"wrong base path", 404, nil, `{"statusCode":404,"message":"Cannot GET /v1/x"}`, `api_url\s+is\s+wrong`, 0},
		{"not the API", 200, nil, "<!doctype html>", `check\s+api_url`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api, srv := newFakeAccount(t)
			var before int32
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(),
				Steps: []resource.TestStep{
					{Config: accountConfig(srv.URL)},
					{
						PreConfig:   func() { before = api.calls.Load(); api.failWith(tc.status, tc.header, tc.body) },
						Config:      accountConfig(srv.URL),
						ExpectError: regexp.MustCompile(tc.want),
					},
					{
						PreConfig: func() {
							if n := api.calls.Load() - before; tc.calls != 0 && n != tc.calls {
								t.Errorf("%d requests during the failed run, want %d", n, tc.calls)
							}
							api.fault.Store(nil)
						},
						Config:           accountConfig(srv.URL),
						ConfigPlanChecks: planEmpty,
					},
				},
			})
		})
	}
}

func TestNoSecretsInProviderLog(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TF_LOG", "JSON") // trace level
	t.Setenv("TF_LOG_PATH_MASK", filepath.Join(dir, "%s.log"))
	api, srv := newFakeAccount(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: accountConfig(srv.URL)},
			{PreConfig: func() { api.certs.set(1, "status", "revoked") }, Config: accountConfig(srv.URL)},
			{PreConfig: func() { api.endpoints.remove("ep-1") }, Config: accountConfig(srv.URL)},
		},
	})
	data, err := os.ReadFile(filepath.Join(dir, t.Name()+".log"))
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for line := range strings.Lines(string(data)) {
		// The test framework logs whole configurations; that isn't the provider.
		if !strings.Contains(line, `"@module":"sdk.helper_resource"`) {
			got.WriteString(line)
		}
	}
	for _, secret := range []string{testAPIKey, "Q1NSU0VDUkVU", "LEAF-v1", "HOOKSECRET", "whsec_", "BEGIN CERT"} {
		if _, after, found := strings.Cut(got.String(), secret); found {
			t.Errorf("the log contains %q, before %.200q", secret, after)
		}
	}
	for _, want := range []string{
		"Requested a certificate", "Certificate issued", "Registered a domain", "Verified a domain",
		"Created an endpoint", "Created an alert channel", "Resource no longer exists in KrakenKey", "Received a KrakenKey API response",
	} {
		if !strings.Contains(got.String(), want) {
			t.Errorf("the log does not contain %q", want)
		}
	}
}

func TestCertificate_revokedOutsideTerraform(t *testing.T) {
	for _, revokeOnDestroy := range []string{"", "revoke_on_destroy = true"} {
		t.Run(revokeOnDestroy, func(t *testing.T) {
			api, srv := newFakeAPI(t)
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(),
				Steps: []resource.TestStep{
					{Config: config(srv.URL, revokeOnDestroy)},
					{
						// Still being revoked: wait and see, it may go back to issued.
						PreConfig:        func() { api.set(1, "status", "revoking") },
						Config:           config(srv.URL, revokeOnDestroy),
						ConfigPlanChecks: planEmpty,
					},
					{
						// The old certificate must not be revoked twice; the API refuses that.
						PreConfig:        func() { api.set(1, "status", "revoked") },
						Config:           config(srv.URL, revokeOnDestroy),
						ConfigPlanChecks: planAction(res, plancheck.ResourceActionReplace),
						Check: resource.ComposeAggregateTestCheckFunc(
							resource.TestCheckResourceAttr(res, "id", "2"),
							resource.TestCheckResourceAttr(res, "status", "issued"),
						),
					},
				},
			})
		})
	}
}

func TestCertificate_failedAfterExpiry(t *testing.T) {
	api, srv := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: config(srv.URL, "")},
			{
				PreConfig: func() {
					api.set(1, "failureReason", "CAA record forbids issuance")
					api.set(1, "status", "failed")
				},
				Config:           config(srv.URL, ""),
				ConfigPlanChecks: planAction(res, plancheck.ResourceActionReplace),
				Check:            resource.TestCheckResourceAttr(res, "id", "2"),
			},
		},
	})
}

func TestCertificate_failedRenewalKeepsCertificate(t *testing.T) {
	api, srv := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: config(srv.URL, "")},
			{
				PreConfig: func() {
					api.set(1, "failureReason", "CAA record forbids issuance")
					api.set(1, "renewalFailedAt", "2026-12-01T00:00:00Z")
				},
				Config:           config(srv.URL, ""),
				ConfigPlanChecks: planEmpty,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "id", "1"),
					resource.TestCheckResourceAttr(res, "status", "issued"),
					resource.TestCheckResourceAttr(res, "cert_pem", "LEAF-v1"),
					resource.TestCheckResourceAttr(res, "failure_reason", "CAA record forbids issuance"),
				),
			},
		},
	})
}

const otherCSR = "-----BEGIN CERTIFICATE REQUEST-----\nT1RIRVI=\n-----END CERTIFICATE REQUEST-----"

func TestCertificate_renewedWithAnotherCSR(t *testing.T) {
	api, srv := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: config(srv.URL, "")},
			{
				// The API shows the new CSR while the renewal runs, and takes it
				// back if the renewal fails.
				PreConfig: func() {
					api.set(1, "rawCsr", otherCSR)
					api.set(1, "status", "renewing")
				},
				Config:           config(srv.URL, ""),
				ConfigPlanChecks: planEmpty,
			},
			{
				// The certificate no longer matches the configured key.
				PreConfig:          func() { api.renew(1) },
				Config:             config(srv.URL, ""),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				Config:           config(srv.URL, "lifecycle { ignore_changes = [csr_pem] }"),
				ConfigPlanChecks: planAction(res, plancheck.ResourceActionNoop),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "id", "1"),
					resource.TestCheckResourceAttr(res, "csr_pem", otherCSR),
					resource.TestCheckResourceAttr(res, "cert_pem", "LEAF-v2"),
				),
			},
			{
				Config:           config(srv.URL, ""),
				ConfigPlanChecks: planAction(res, plancheck.ResourceActionReplace),
				Check:            resource.TestCheckResourceAttr(res, "id", "2"),
			},
		},
	})
}

func TestCertificate_renewedByConnector(t *testing.T) {
	api, srv := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: config(srv.URL, "")},
			{
				PreConfig: func() {
					api.set(1, "managedBy", "connector")
					api.set(1, "rawCsr", otherCSR)
					api.renew(1)
				},
				Config:           config(srv.URL, ""),
				ConfigPlanChecks: planEmpty,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(res, "id", "1"),
					resource.TestCheckResourceAttr(res, "cert_pem", "LEAF-v2"),
				),
			},
		},
	})
}

func TestCertificate_reformattedCSR(t *testing.T) {
	api, srv := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: config(srv.URL, "")},
			{
				PreConfig: func() {
					api.set(1, "rawCsr", "-----BEGIN CERTIFICATE REQUEST-----\r\nTE\r\nST\r\n-----END CERTIFICATE REQUEST-----")
				},
				Config:           config(srv.URL, ""),
				ConfigPlanChecks: planEmpty,
			},
		},
	})
}

// A setting changed in the dashboard is set back in place, and nothing that
// uses the certificate sees it as changing.
func TestCertificate_autoRenewChangedOutsideTerraform(t *testing.T) {
	api, srv := newFakeAPI(t)
	cfg := config(srv.URL, "") + `
resource "terraform_data" "deploy" {
  triggers_replace = krakenkey_certificate.test.expires_at_unix
  input            = krakenkey_certificate.test.fullchain_pem
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				PreConfig: func() { api.set(1, "autoRenew", false) },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(res, plancheck.ResourceActionUpdate),
					plancheck.ExpectResourceAction("terraform_data.deploy", plancheck.ResourceActionNoop),
				}},
				Check: resource.TestCheckResourceAttr(res, "auto_renew", "true"),
			},
		},
	})
}

func TestCertificate_revokeOnDestroyOfAnotherMember(t *testing.T) {
	api, srv := newFakeAPI(t)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: config(srv.URL, "revoke_on_destroy = true")},
			{
				PreConfig:   func() { api.mu.Lock(); api.foreign[1] = true; api.mu.Unlock() },
				Config:      config(srv.URL, "revoke_on_destroy = true"),
				Destroy:     true,
				ExpectError: regexp.MustCompile(`Only\s+the\s+member`),
			},
			{
				PreConfig: func() { api.mu.Lock(); api.foreign[1] = false; api.mu.Unlock() },
				Config:    config(srv.URL, "revoke_on_destroy = true"),
			},
		},
	})
}

// The certificate request is in; a short outage while waiting must not lose it.
func TestCertificate_outageWhileWaiting(t *testing.T) {
	api, srv := newFakeAccount(t)
	fail := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// More failures than one request retries.
		if r.Method == http.MethodGet && api.calls.Load() <= 6 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		api.certs.serve(w, r)
	})
	api.fault.Store(&fail)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: config(srv.URL, ""), Check: resource.TestCheckResourceAttr(res, "id", "1")},
		},
	})
}

func TestCertificate_createTimeout(t *testing.T) {
	api, srv := newFakeAccount(t)
	stuck := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"id":1,"status":"issuing"}`))
			return
		}
		api.certs.serve(w, r)
	})
	api.fault.Store(&stuck)
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{
				Config:      config(srv.URL, `timeouts = { create = "300ms" }`),
				ExpectError: regexp.MustCompile(`still\s+issuing\s+when\s+Terraform\s+stopped\s+waiting[\s\S]*terraform\s+untaint`),
			},
		},
	})
}

func TestEndpoint_changedOutsideTerraform(t *testing.T) {
	api, srv := newFakeEndpointAPI(t)
	cfg := endpointConfig(srv.URL, `host  = "example.com"
  label = "Public site"`) + `
resource "krakenkey_endpoint_region" "test" {
  endpoint_id = krakenkey_endpoint.test.id
  region      = "us-east-1"
}
`
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{Config: cfg},
			{
				// Regions added elsewhere are not Terraform's: no diff.
				PreConfig:        func() { api.addRegion("ep-1", "eu-west-1") },
				Config:           cfg,
				ConfigPlanChecks: planEmpty,
			},
			{
				PreConfig: func() {
					api.mu.Lock()
					defer api.mu.Unlock()
					sni := "other.example.com"
					e := api.endpoints["ep-1"]
					e.Label, e.SNI, e.IsActive = nil, &sni, false
				},
				Config:           cfg,
				ConfigPlanChecks: planAction(endpointRes, plancheck.ResourceActionUpdate),
				Check: func(*terraform.State) error {
					e := api.endpoint("ep-1")
					if e.Label == nil || *e.Label != "Public site" || e.SNI != nil || !e.IsActive {
						return fmt.Errorf("settings were not restored: %+v", e)
					}
					if len(e.Regions) != 2 {
						return fmt.Errorf("regions = %v, want both kept", e.Regions)
					}
					return nil
				},
			},
			{
				PreConfig: func() { api.remove("ep-1") },
				Config:    cfg,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(endpointRes, plancheck.ResourceActionCreate),
					plancheck.ExpectResourceAction(endpointRegionRes, plancheck.ResourceActionCreate),
				}},
			},
		},
	})
}

func TestInvalidInput(t *testing.T) {
	_, srv := newFakeAccount(t)
	provider := endpointProvider(srv.URL)
	csr := func(s string) string {
		return fmt.Sprintf("%s\nresource \"krakenkey_certificate\" \"test\" {\n  csr_pem = %q\n}\n", provider, s)
	}
	for name, tc := range map[string]struct{ config, want string }{
		"private key":     {csr("-----BEGIN PRIVATE KEY-----\nS0VZ\n-----END PRIVATE KEY-----"), `contains\s+a\s+private\s+key`},
		"certificate":     {csr("-----BEGIN CERTIFICATE-----\nS0VZ\n-----END CERTIFICATE-----"), `BEGIN\s+CERTIFICATE\s+REQUEST`},
		"leading newline": {csr("\n" + otherCSR), `nothing\s+before`},
		"long CSR":        {csr(strings.Replace(otherCSR, "T1", strings.Repeat("A", 10000), 1)), `accepts\s+up\s+to\s+10000`},
		"URL as host":     {endpointConfig(srv.URL, `host = "https://example.com/"`), `not\s+a\s+domain\s+name`},
		"IP as host":      {endpointConfig(srv.URL, `host = "192.0.2.1"`), `is\s+an\s+IP\s+address`},
		"long label":      {endpointConfig(srv.URL, `host = "example.com"`+"\n  label = \""+strings.Repeat("a", 101)+`"`), `accepts\s+up\s+to\s+100`},
		"domain as URL":   {domainConfig(srv.URL, "https://example.com", "", false, ""), `not\s+a\s+domain\s+name`},
		"api_url":         {endpointConfig("api.krakenkey.io", `host = "example.com"`), `must\s+be\s+a\s+full\s+URL`},
		"unknown api_url": {strings.Replace(endpointConfig("X", `host = "example.com"`), `"X"`, "terraform_data.x.id", 1) +
			"resource \"terraform_data\" \"x\" {}\n", `Unknown\s+api_url`},
	} {
		t.Run(name, func(t *testing.T) {
			resource.UnitTest(t, resource.TestCase{
				ProtoV6ProviderFactories: factories(),
				Steps:                    []resource.TestStep{{Config: tc.config, ExpectError: regexp.MustCompile(tc.want)}},
			})
		})
	}
}
