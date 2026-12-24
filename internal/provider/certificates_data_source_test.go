package provider

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestCertificatesDataSource(t *testing.T) {
	api, srv := newFakeAPI(t)
	csr := func(cn string, sans ...string) map[string]any {
		alt := []any{}
		for _, s := range sans {
			alt = append(alt, map[string]any{"type": 2, "value": s})
		}
		return map[string]any{
			"subject":    []any{map[string]any{"name": "commonName", "shortName": "CN", "value": cn}},
			"extensions": []any{map[string]any{"name": "subjectAltName", "altNames": alt}},
		}
	}
	api.certs[10] = map[string]any{
		"id": 10, "status": "issued", "rawCsr": "CSR", "parsedCsr": csr("example.com", "example.com", "www.example.com"),
		"crtPem": "LEAF", "chainPem": "CHAIN", "autoRenew": true, "renewalCount": 3, "managedBy": nil,
		"expiresAt": "2027-01-01T00:00:00.000Z", "renewAfter": "2026-12-02T00:00:00.000Z", "failureReason": nil,
	}
	api.certs[2] = map[string]any{
		"id": 2, "status": "failed", "parsedCsr": csr("*.sub.example.com"), "autoRenew": true, "renewalCount": 0,
		"expiresAt": nil, "renewAfter": nil, "failureReason": "ACME challenge delegation missing",
	}
	api.certs[3] = map[string]any{
		"id": 3, "status": "awaiting_csr", "rawCsr": nil, "parsedCsr": nil, "requestedNames": []string{"notexample.com"},
		"autoRenew": true, "renewalCount": 0, "managedBy": "connector", "expiresAt": nil, "renewAfter": "2026-12-01T00:00:00.000Z",
	}

	cfg := certDSProvider(srv.URL) + `
data "krakenkey_certificates" "all" {}

data "krakenkey_certificates" "domain" {
  domain = "example.com"
}

data "krakenkey_certificates" "valid" {
  domain   = "example.com"
  statuses = ["issued", "renewing"]
}

data "krakenkey_certificates" "none" {
  statuses = ["revoked"]
}
`
	const ds = "data.krakenkey_certificates."
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{
				Config:      certDSProvider(srv.URL) + `data "krakenkey_certificates" "test" { statuses = ["active"] }`,
				ExpectError: regexp.MustCompile(`"active"\s+is\s+not\s+a\s+known\s+certificate\s+status`),
			},
			{
				Config:      certDSProvider(srv.URL) + `data "krakenkey_certificates" "test" { domain = "*.example.com" }`,
				ExpectError: regexp.MustCompile(`Wildcard`),
			},
			{
				Config: cfg,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(ds+"all", "certificates.#", "3"),
					resource.TestCheckResourceAttr(ds+"all", "certificates.0.id", "2"),
					resource.TestCheckResourceAttr(ds+"all", "certificates.0.failure_reason", "ACME challenge delegation missing"),
					resource.TestCheckNoResourceAttr(ds+"all", "certificates.0.expires_at"),
					resource.TestCheckNoResourceAttr(ds+"all", "certificates.0.expires_at_unix"),
					resource.TestCheckResourceAttr(ds+"all", "certificates.1.id", "3"),
					resource.TestCheckResourceAttr(ds+"all", "certificates.1.names.0", "notexample.com"),
					resource.TestCheckResourceAttr(ds+"all", "certificates.1.managed_by", "connector"),
					resource.TestCheckResourceAttr(ds+"all", "certificates.2.id", "10"),

					resource.TestCheckResourceAttr(ds+"domain", "certificates.#", "2"),
					resource.TestCheckResourceAttr(ds+"domain", "certificates.0.names.0", "*.sub.example.com"),

					resource.TestCheckResourceAttr(ds+"valid", "certificates.#", "1"),
					resource.TestCheckResourceAttr(ds+"valid", "certificates.0.names.#", "2"),
					resource.TestCheckResourceAttr(ds+"valid", "certificates.0.status", "issued"),
					resource.TestCheckResourceAttr(ds+"valid", "certificates.0.auto_renew", "true"),
					resource.TestCheckResourceAttr(ds+"valid", "certificates.0.renewal_count", "3"),
					resource.TestCheckResourceAttr(ds+"valid", "certificates.0.expires_at", "2027-01-01T00:00:00Z"),
					resource.TestCheckResourceAttr(ds+"valid", "certificates.0.expires_at_unix", "1798761600"),
					resource.TestCheckResourceAttr(ds+"valid", "certificates.0.renew_after", "2026-12-02T00:00:00Z"),

					resource.TestCheckResourceAttr(ds+"none", "certificates.#", "0"),
				),
			},
		},
	})
}

// A large account answers with several megabytes at once.
func TestCertificatesDataSource_large(t *testing.T) {
	api, srv := newFakeAPI(t)
	pem := make([]byte, 6<<10)
	for i := range pem {
		pem[i] = 'A'
	}
	for id := 1; id <= 1000; id++ {
		api.certs[id] = map[string]any{"id": id, "status": "issued", "crtPem": string(pem), "requestedNames": []string{fmt.Sprintf("n%d.example.com", id)}}
	}
	resource.UnitTest(t, resource.TestCase{
		ProtoV6ProviderFactories: factories(),
		Steps: []resource.TestStep{
			{
				Config: certDSProvider(srv.URL) + `data "krakenkey_certificates" "test" { domain = "n999.example.com" }`,
				Check:  resource.TestCheckResourceAttr("data.krakenkey_certificates.test", "certificates.0.id", "999"),
			},
		},
	})
}
