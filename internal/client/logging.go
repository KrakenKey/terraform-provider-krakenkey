package client

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"

	"github.com/hashicorp/terraform-plugin-log/tflog"
)

// loggedFields are the only JSON fields whose values reach the trace log.
// Everything else is left out, so CSRs, PEMs, webhook URLs, signing secrets and
// fields the API adds later stay out without anyone having to remember them.
var loggedFields = map[string]bool{
	// Certificates
	"id": true, "status": true, "autoRenew": true, "managedBy": true, "requestedNames": true,
	"renewalCount": true, "expiresAt": true, "renewAfter": true, "renewalQueuedAt": true,
	"renewalFailedAt": true, "failureReason": true, "revokedAt": true,
	// Domains and endpoints
	"hostname": true, "isVerified": true, "host": true, "port": true, "sni": true, "label": true,
	"isActive": true, "hostedRegions": true, "region": true,
	// Alert channels
	"type": true, "name": true, "events": true, "enabled": true,
	// Errors
	"statusCode": true, "message": true, "error": true, "code": true, "limit": true, "current": true, "plan": true,
	"createdAt": true, "updatedAt": true,
}

const omitted = "(omitted)"

// maxLoggedBody keeps large certificate lists out of the log.
const maxLoggedBody = 64 << 10

// secretPatterns catch a key or PEM that turns up inside a logged message.
var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`kk_[A-Za-z0-9_-]+`),
	regexp.MustCompile(`-----BEGIN [\s\S]*(-----END [A-Z ]+-----|$)`),
}

// maskSecrets removes the given values, and anything that looks like an API key
// or PEM, from everything logged with the returned context.
func maskSecrets(ctx context.Context, secrets ...string) context.Context {
	for _, s := range secrets {
		if s != "" {
			ctx = tflog.MaskLogStrings(ctx, s)
		}
	}
	return tflog.MaskLogRegexes(ctx, secretPatterns...)
}

func traceBody(ctx context.Context, msg string, fields map[string]any, body []byte) {
	if len(body) > 0 {
		tflog.Trace(ctx, msg, fields, map[string]any{"body": loggableBody(body)})
	}
}

// loggableBody returns a JSON body with only the values of loggedFields.
func loggableBody(body []byte) string {
	if len(body) > maxLoggedBody {
		return fmt.Sprintf("(%d bytes)", len(body))
	}
	var v any
	if json.Unmarshal(body, &v) != nil {
		return fmt.Sprintf("(%d bytes, not JSON)", len(body))
	}
	switch v.(type) {
	case map[string]any, []any:
	default:
		return omitted
	}
	out, err := json.Marshal(omitUnlisted(v))
	if err != nil {
		return omitted
	}
	return string(out)
}

func omitUnlisted(v any) any {
	switch v := v.(type) {
	case map[string]any:
		for key, value := range v {
			if loggedFields[key] {
				v[key] = omitUnlisted(value)
			} else if value != nil {
				v[key] = omitted
			}
		}
	case []any:
		for i := range v {
			v[i] = omitUnlisted(v[i])
		}
	}
	return v
}
