package provider

import (
	"context"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// stringCheck is a validator made from a function that returns what is wrong
// with a value, or "" when it is fine. The problem must not repeat a value that
// could be secret.
type stringCheck struct {
	description string
	problem     func(string) string
}

func (v stringCheck) Description(context.Context) string { return v.description }

func (v stringCheck) MarkdownDescription(context.Context) string { return v.description }

func (v stringCheck) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if problem := v.problem(req.ConfigValue.ValueString()); problem != "" {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid "+req.Path.String(), problem)
	}
}

// csrPattern is the API's own check.
var csrPattern = regexp.MustCompile(`^-----BEGIN CERTIFICATE REQUEST-----[\s\S]+-----END CERTIFICATE REQUEST-----\s*$`)

const maxCSRLength = 10000

var csrValidator = stringCheck{
	description: "a PEM certificate signing request",
	problem: func(csr string) string {
		switch {
		case strings.Contains(csr, "PRIVATE KEY-----"):
			return "This is or contains a private key. KrakenKey only takes the CSR; keep the key out of this argument."
		case !csrPattern.MatchString(csr):
			return "It must be one PEM block that starts with -----BEGIN CERTIFICATE REQUEST----- and has nothing before or after it."
		case len(csr) > maxCSRLength:
			return fmt.Sprintf("It is %d characters long; KrakenKey accepts up to %d.", len(csr), maxCSRLength)
		}
		return ""
	},
}

// hostProblem catches a URL, host:port or IP address where a DNS name is
// needed. Everything else is left to the API.
func hostProblem(host string) string {
	switch {
	case net.ParseIP(host) != nil:
		return fmt.Sprintf("%q is an IP address; use a DNS name.", host)
	case strings.ContainsAny(host, "/:@ \t\r\n") || !strings.Contains(host, "."):
		return fmt.Sprintf("%q is not a domain name. Use the name alone, for example www.example.com, without a scheme, port or path.", host)
	}
	return ""
}

func maxLength(limit int) stringCheck {
	return stringCheck{
		description: fmt.Sprintf("up to %d characters", limit),
		problem: func(s string) string {
			if n := utf8.RuneCountInString(s); n > limit {
				return fmt.Sprintf("It is %d characters long; KrakenKey accepts up to %d.", n, limit)
			}
			return ""
		},
	}
}

// setOneOf checks every element of a set of strings against a fixed list. noun
// says what the elements are, for example "alert event".
type setOneOf struct {
	allowed []string
	noun    string
}

func (v setOneOf) Description(context.Context) string {
	return "each element must be one of: " + strings.Join(v.allowed, ", ")
}

func (v setOneOf) MarkdownDescription(ctx context.Context) string { return v.Description(ctx) }

func (v setOneOf) ValidateSet(_ context.Context, req validator.SetRequest, resp *validator.SetResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	for _, el := range req.ConfigValue.Elements() {
		s, ok := el.(types.String)
		if !ok || s.IsNull() || s.IsUnknown() {
			continue
		}
		if !slices.Contains(v.allowed, s.ValueString()) {
			resp.Diagnostics.AddAttributeError(req.Path, "Invalid "+v.noun,
				fmt.Sprintf("%q is not a known %s; use one of: %s.", s.ValueString(), v.noun, strings.Join(v.allowed, ", ")))
		}
	}
}
