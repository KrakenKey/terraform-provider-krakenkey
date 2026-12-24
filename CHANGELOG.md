# Changelog

Changes before 0.3.0 are in the [GitHub releases](https://github.com/KrakenKey/terraform-provider-krakenkey/releases).

## Unreleased

## v0.3.0 (2026-12-24)

### Added

- Data source `krakenkey_certificates` lists certificates, optionally only those for a domain or with certain statuses.
- Debug logging. `TF_LOG_PROVIDER=DEBUG` shows each API request with its status and duration, retries, polling, and why a resource left the state. `TRACE` adds request and response bodies with only known harmless fields. API keys, CSRs, PEMs, webhook URLs and signing secrets are never logged.
- `krakenkey_alert_channel` accepts the `deploy.failed` and `connector.stale` events. They are not in the default set.

### Changed

- `krakenkey_certificate`: a certificate that was revoked outside Terraform, or that is `failed`, is now planned for replacement. Before, it stayed in state and the plan was empty.
- `krakenkey_certificate`: a plan shows a warning while the last renewal has failed and the previous certificate is still in use.
- `krakenkey_certificate`: a new CSR on a certificate managed by a KrakenKey connector no longer plans a replacement. The connector makes a new key and CSR for every renewal.
- `krakenkey_certificate`: changing `auto_renew` or `revoke_on_destroy` no longer shows the PEM and expiry attributes, and everything that uses them, as changing.
- `krakenkey_certificate` data source: the PEM and expiry attributes stay set during a renewal.
- A CSR that is not a CSR, a URL or IP address used as a host, a label that is too long and an invalid `api_url` are reported by `terraform validate` or `plan` instead of by the API.
- An `api_key` or `api_url` that is not known until apply is an error. Before, the provider quietly used the environment variable or the default.

### Fixed

- `chain_pem` was always empty, in the resource and the data source. `fullchain_pem` was not affected.
- A 404 that did not come from the KrakenKey API, for example from a proxy while the API restarts or because of a wrong `api_url`, removed resources from state. It is now an error, and reads are retried first.
- After the API rejects a key, no more requests are sent with it. A plan with ten or more resources and a bad key could lock the caller's IP address out for 15 minutes.
- `revoke_on_destroy` failed on a certificate that was already revoked, and reported success without revoking a certificate requested by another member of the organization.
- Creating a certificate survives an API outage while it waits for issuance, and a retry that arrives while the API still works on the first request.
- Certificate lists larger than 4 MiB can be read.
- A rate limit of less than 30 seconds was reported as "try again in 0s".
