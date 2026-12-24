# Certificates in use for example.com and its subdomains. "renewing" keeps a
# certificate in the list while its renewal runs.
data "krakenkey_certificates" "example" {
  domain   = "example.com"
  statuses = ["issued", "renewing"]
}

output "expiry_dates" {
  value = { for c in data.krakenkey_certificates.example.certificates : c.id => c.expires_at }
}

# Certificates that need attention.
data "krakenkey_certificates" "failed" {
  statuses = ["failed"]
}

output "failures" {
  value = { for c in data.krakenkey_certificates.failed.certificates : c.id => c.failure_reason }
}
