package client

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
)

// Certificate statuses returned by the API.
const (
	// StatusAwaitingCSR is a certificate requested by name, which a connector
	// issues with its own CSR.
	StatusAwaitingCSR = "awaiting_csr"
	StatusPending     = "pending"
	StatusIssuing     = "issuing"
	StatusIssued      = "issued"
	StatusFailed      = "failed"
	StatusRenewing    = "renewing"
	StatusRevoking    = "revoking"
	StatusRevoked     = "revoked"
)

// CertificateStatuses lists every status, in lifecycle order.
var CertificateStatuses = []string{
	StatusAwaitingCSR, StatusPending, StatusIssuing, StatusIssued,
	StatusFailed, StatusRenewing, StatusRevoking, StatusRevoked,
}

// ManagedByConnector marks a certificate that a customer-hosted connector
// renews, with a new key and CSR each time.
const ManagedByConnector = "connector"

type Certificate struct {
	ID            int        `json:"id"`
	Status        string     `json:"status"`
	RawCSR        string     `json:"rawCsr"`
	CrtPEM        *string    `json:"crtPem"`
	ChainPEM      *string    `json:"chainPem"`
	ExpiresAt     *time.Time `json:"expiresAt"`
	AutoRenew     bool       `json:"autoRenew"`
	ManagedBy     *string    `json:"managedBy"`
	RenewalCount  int        `json:"renewalCount"`
	RenewAfter    *time.Time `json:"renewAfter"`
	FailureReason *string    `json:"failureReason"`
	// RenewalFailedAt is set while the last renewal has failed and the
	// certificate before it was kept (status issued).
	RenewalFailedAt *time.Time `json:"renewalFailedAt"`
	// RequestedNames is set for certificates requested by name.
	RequestedNames []string   `json:"requestedNames"`
	ParsedCSR      *parsedCSR `json:"parsedCsr"`
}

type parsedCSR struct {
	Subject []struct {
		ShortName string `json:"shortName"`
		Value     any    `json:"value"`
	} `json:"subject"`
	Extensions []struct {
		AltNames []struct {
			Type  int    `json:"type"`
			Value string `json:"value"`
		} `json:"altNames"`
	} `json:"extensions"`
}

const altNameDNS = 2

// Names returns the DNS names the certificate covers, in lowercase and without
// duplicates: the common name and SANs of its CSR or, before there is one, the
// names it was requested with.
func (c *Certificate) Names() []string {
	names := []string{}
	add := func(name string) {
		name = strings.ToLower(name)
		if name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	if c.ParsedCSR == nil {
		for _, name := range c.RequestedNames {
			add(name)
		}
		return names
	}
	for _, attr := range c.ParsedCSR.Subject {
		if cn, ok := attr.Value.(string); ok && attr.ShortName == "CN" {
			add(cn)
		}
	}
	for _, ext := range c.ParsedCSR.Extensions {
		for _, alt := range ext.AltNames {
			if alt.Type == altNameDNS {
				add(alt.Value)
			}
		}
	}
	return names
}

type Chain struct {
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

// ListCertificates returns every certificate the key can see, including those
// of other members of the user's organization, ordered by ID. The API answers
// with all of them at once and has no filters.
func (c *Client) ListCertificates(ctx context.Context) ([]Certificate, error) {
	var out []Certificate
	if err := c.do(ctx, http.MethodGet, "/certs/tls", nil, &out); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b Certificate) int { return a.ID - b.ID })
	return out, nil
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
