package provider

import (
	"bytes"
	"context"
	"encoding/pem"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/krakenkey/terraform-provider-krakenkey/internal/client"
)

var (
	_ resource.Resource                = (*certificateResource)(nil)
	_ resource.ResourceWithConfigure   = (*certificateResource)(nil)
	_ resource.ResourceWithImportState = (*certificateResource)(nil)
	_ resource.ResourceWithModifyPlan  = (*certificateResource)(nil)
)

const defaultCreateTimeout = 20 * time.Minute

func NewCertificateResource() resource.Resource {
	return &certificateResource{}
}

type certificateResource struct {
	data *providerData
}

type certificateModel struct {
	ID              types.String   `tfsdk:"id"`
	CSRPEM          types.String   `tfsdk:"csr_pem"`
	AutoRenew       types.Bool     `tfsdk:"auto_renew"`
	RevokeOnDestroy types.Bool     `tfsdk:"revoke_on_destroy"`
	Status          types.String   `tfsdk:"status"`
	FailureReason   types.String   `tfsdk:"failure_reason"`
	CertPEM         types.String   `tfsdk:"cert_pem"`
	ChainPEM        types.String   `tfsdk:"chain_pem"`
	FullchainPEM    types.String   `tfsdk:"fullchain_pem"`
	ExpiresAt       types.String   `tfsdk:"expires_at"`
	ExpiresAtUnix   types.Int64    `tfsdk:"expires_at_unix"`
	RenewalCount    types.Int64    `tfsdk:"renewal_count"`
	Timeouts        timeouts.Value `tfsdk:"timeouts"`
}

func (r *certificateResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_certificate"
}

func (r *certificateResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "A TLS certificate issued by KrakenKey from a CSR. KrakenKey never sees the private key. " +
			"Every name in the CSR must be on a verified domain in the account. " +
			"A certificate that was revoked outside Terraform, or that failed, is replaced on the next apply.",
		Attributes: map[string]schema.Attribute{
			"id": schema.StringAttribute{
				Description:   "Certificate ID.",
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"csr_pem": schema.StringAttribute{
				Description: "PEM certificate signing request, for example tls_cert_request.cert_request_pem. Changing it issues a new certificate. " +
					"If something else renews the certificate with a new key and CSR, such as the CLI, the next plan replaces it to go back to this " +
					"CSR; set lifecycle { ignore_changes = [csr_pem] } to accept the new one instead. That is not needed for a certificate " +
					"managed by a KrakenKey connector: its CSR changes are ignored.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators:    []validator.String{csrValidator},
			},
			"auto_renew": schema.BoolAttribute{
				Description: "Let KrakenKey renew the certificate inside the plan's renewal window, reusing the same CSR and key. Default true.",
				Optional:    true,
				Computed:    true,
				Default:     booldefault.StaticBool(true),
			},
			"revoke_on_destroy": schema.BoolAttribute{
				Description: "Revoke the certificate when the resource is destroyed or replaced. Default false: the certificate " +
					"is only removed from state and stays valid in KrakenKey until it expires.",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"status":         keptString(strings.Join(client.CertificateStatuses, ", ") + "."),
			"failure_reason": keptString("Why the last issuance or renewal failed, if it did."),
			"cert_pem":       keptString("Leaf certificate. Most servers want fullchain_pem instead."),
			"chain_pem":      keptString("Intermediate certificates only."),
			"fullchain_pem":  keptString("Leaf plus intermediates. Deploy this one."),
			"expires_at":     keptString("Expiry, RFC 3339."),
			"expires_at_unix": schema.Int64Attribute{
				Description: "Expiry as a Unix timestamp. It changes on every renewal, so it works as a *_wo_version for " +
					"resources that need to re-read a write-only private key when the certificate changes.",
				Computed:      true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"renewal_count": schema.Int64Attribute{
				Description:   "Number of renewals so far.",
				Computed:      true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{Create: true}),
		},
	}
}

func computedString(desc string) schema.StringAttribute {
	return schema.StringAttribute{Description: desc, Computed: true}
}

// keptString is a computed attribute that an update in place leaves as it is, so
// that changing auto_renew doesn't show every resource that uses the
// certificate as changing too.
func keptString(desc string) schema.StringAttribute {
	return schema.StringAttribute{
		Description:   desc,
		Computed:      true,
		PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
	}
}

func (r *certificateResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("got %T", req.ProviderData))
		return
	}
	r.data = data
}

// ModifyPlan replaces a certificate that can no longer be used: one that was
// revoked, or whose issuance failed (or whose renewal failed after it had
// expired). KrakenKey keeps a certificate issued when a renewal fails earlier.
func (r *certificateResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.State.Raw.IsNull() || req.Plan.Raw.IsNull() {
		return
	}
	var plan, state certificateModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	status := state.Status.ValueString()
	if status != client.StatusRevoked && status != client.StatusFailed {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("status"), types.StringUnknown())...)
	resp.RequiresReplace.Append(path.Root("status"))
	if status == client.StatusRevoked && plan.CSRPEM.Equal(state.CSRPEM) {
		resp.Diagnostics.AddWarning(
			fmt.Sprintf("Certificate %s was revoked", state.ID.ValueString()),
			"Terraform plans to replace it with a new certificate for the same CSR, and so for the same private key. "+
				"If the key may have leaked, create a new key and CSR first. "+
				"If the certificate is no longer needed, remove the resource from the configuration.",
		)
	}
}

func (r *certificateResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan certificateModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout, diags := plan.Timeouts.Create(ctx, defaultCreateTimeout)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	c := r.data.client
	id, err := c.CreateCertificate(ctx, plan.CSRPEM.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Could not submit the CSR", err.Error())
		return
	}
	// Save the ID straight away so a timeout or failure below doesn't orphan the certificate.
	plan.ID = types.StringValue(strconv.Itoa(id))
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), plan.ID)...)
	tflog.Info(ctx, "Requested a certificate", map[string]any{"id": id})

	if !plan.AutoRenew.ValueBool() {
		if err := c.SetAutoRenew(ctx, id, false); err != nil {
			resp.Diagnostics.AddError("Could not turn off auto-renew", err.Error())
			return
		}
	}

	cert, err := r.waitForIssued(ctx, id)
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Certificate %d was not issued", id), err.Error())
		return
	}
	tflog.Info(ctx, "Certificate issued", map[string]any{"id": id, "names": cert.Names()})
	resp.Diagnostics.Append(r.apply(ctx, cert, &plan)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, plan)...)
}

// waitForIssued polls until the certificate is issued, fails, or ctx ends. The
// request is already in, so a server or connection error doesn't end the wait.
func (r *certificateResource) waitForIssued(ctx context.Context, id int) (*client.Certificate, error) {
	ticker := time.NewTicker(r.data.pollInterval)
	defer ticker.Stop()
	last := client.StatusPending
	for {
		cert, err := r.data.client.GetCertificate(ctx, id)
		if err != nil {
			if !client.IsTransient(err) {
				return nil, err
			}
			tflog.Warn(ctx, "Could not check the certificate; still waiting", map[string]any{"id": id, "error": err.Error()})
		} else {
			last = cert.Status
			switch cert.Status {
			case client.StatusIssued:
				return cert, nil
			case client.StatusFailed:
				return nil, fmt.Errorf("issuance failed: %s", failureReason(cert))
			case client.StatusPending, client.StatusIssuing:
				tflog.Debug(ctx, "Waiting for the certificate", map[string]any{"id": id, "status": cert.Status})
			default:
				return nil, fmt.Errorf("unexpected status %q while waiting for issuance", cert.Status)
			}
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("still %s when Terraform stopped waiting (%w). KrakenKey keeps working on it. "+
				"Once it is issued, `terraform untaint <address>` keeps this certificate; otherwise the next apply requests a new one", last, ctx.Err())
		case <-ticker.C:
		}
	}
}

func (r *certificateResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var state certificateModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := strconv.Atoi(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid certificate ID", err.Error())
		return
	}
	cert, err := r.data.client.GetCertificate(ctx, id)
	if client.IsNotFound(err) {
		logGone(ctx, "krakenkey_certificate", state.ID.ValueString())
		resp.State.RemoveResource(ctx)
		return
	}
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Could not read certificate %d", id), err.Error())
		return
	}
	// Imported resources have no CSR yet, so take it from the API. Otherwise keep
	// the configured value unless the certificate now has another CSR.
	if state.CSRPEM.IsNull() || csrReplaced(cert, state.CSRPEM.ValueString()) {
		if !state.CSRPEM.IsNull() {
			tflog.Warn(ctx, "Certificate was renewed with another CSR outside Terraform", map[string]any{"id": id})
		}
		state.CSRPEM = types.StringValue(cert.RawCSR)
	}
	if cert.Status == client.StatusIssued && cert.RenewalFailedAt != nil {
		resp.Diagnostics.AddWarning(fmt.Sprintf("The last renewal of certificate %d failed", id),
			fmt.Sprintf("%s\n\nThe current certificate is still valid, until %s.", failureReason(cert), timeString(cert.ExpiresAt).ValueString()))
	}
	if state.RevokeOnDestroy.IsNull() {
		state.RevokeOnDestroy = types.BoolValue(false)
	}
	resp.Diagnostics.Append(r.apply(ctx, cert, &state)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *certificateResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state certificateModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := strconv.Atoi(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid certificate ID", err.Error())
		return
	}
	if !plan.AutoRenew.Equal(state.AutoRenew) {
		tflog.Info(ctx, "Changing auto-renew", map[string]any{"id": id, "auto_renew": plan.AutoRenew.ValueBool()})
		if err := r.data.client.SetAutoRenew(ctx, id, plan.AutoRenew.ValueBool()); err != nil {
			resp.Diagnostics.AddError("Could not update auto-renew", err.Error())
			return
		}
	}
	// The plan promised that the computed values stay as they are. If the
	// certificate was renewed meanwhile, the next refresh picks that up.
	state.AutoRenew, state.RevokeOnDestroy = plan.AutoRenew, plan.RevokeOnDestroy
	state.CSRPEM, state.Timeouts = plan.CSRPEM, plan.Timeouts
	resp.Diagnostics.Append(resp.State.Set(ctx, state)...)
}

func (r *certificateResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var state certificateModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	id, err := strconv.Atoi(state.ID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Invalid certificate ID", err.Error())
		return
	}
	if !state.RevokeOnDestroy.ValueBool() {
		if !revocable(state.Status.ValueString()) {
			return
		}
		resp.Diagnostics.AddWarning(
			fmt.Sprintf("Certificate %d kept in KrakenKey", id),
			"The certificate was removed from Terraform state but is still valid, and KrakenKey keeps renewing it if auto-renew is on. "+
				"Revoke it in the dashboard or with `krakenkey cert revoke "+state.ID.ValueString()+"` if it is no longer used, "+
				"or set revoke_on_destroy = true.",
		)
		return
	}
	// Look first: the API refuses to revoke a certificate twice, and answers 404
	// both for a certificate that is gone and for one of another member of the
	// organization that this key's owner may not revoke.
	cert, err := r.data.client.GetCertificate(ctx, id)
	if client.IsNotFound(err) {
		return
	}
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Could not read certificate %d", id), err.Error())
		return
	}
	if !revocable(cert.Status) {
		return
	}
	err = r.data.client.RevokeCertificate(ctx, id)
	if client.IsNotFound(err) {
		resp.Diagnostics.AddError(fmt.Sprintf("Could not revoke certificate %d", id),
			"Only the member of the organization who requested the certificate, or an owner or admin, can revoke it. "+
				"Ask one of them to revoke it, or set revoke_on_destroy = false, apply, and destroy again.")
		return
	}
	if err != nil {
		resp.Diagnostics.AddError(fmt.Sprintf("Could not revoke certificate %d", id), err.Error())
		return
	}
	tflog.Info(ctx, "Revoked a certificate", map[string]any{"id": id})
}

// revocable reports whether a certificate with this status is, or may become,
// valid.
func revocable(status string) bool {
	switch status {
	case client.StatusRevoked, client.StatusRevoking, client.StatusFailed, client.StatusAwaitingCSR:
		return false
	}
	return true
}

// csrReplaced reports whether something other than Terraform renewed the
// certificate with another CSR.
//
// It only looks at issued certificates: during a renewal the API already shows
// the new CSR, and goes back to the old one if the renewal fails. A connector
// uses a new key and CSR for every renewal, so for its certificates a new CSR is
// normal; replacing them would undo each renewal.
func csrReplaced(cert *client.Certificate, csrPEM string) bool {
	if cert.Status != client.StatusIssued || (cert.ManagedBy != nil && *cert.ManagedBy == client.ManagedByConnector) {
		return false
	}
	// Compare the content, so line endings and wrapping don't count.
	have, _ := pem.Decode([]byte(cert.RawCSR))
	want, _ := pem.Decode([]byte(csrPEM))
	if have == nil || want == nil {
		return strings.TrimSpace(cert.RawCSR) != strings.TrimSpace(csrPEM)
	}
	return !bytes.Equal(have.Bytes, want.Bytes)
}

func failureReason(cert *client.Certificate) string {
	if cert.FailureReason == nil {
		return "KrakenKey gave no reason."
	}
	return *cert.FailureReason
}

func (r *certificateResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	if _, err := strconv.Atoi(req.ID); err != nil {
		resp.Diagnostics.AddError("Invalid import ID", "Import a certificate by its numeric ID.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), req.ID)...)
}

// apply copies the API's view of the certificate into m. The PEMs only change
// when the API has a certificate in use: while one is failed or revoked the last
// issued certificate is kept, so resources that deploy it don't see it
// disappear.
func (r *certificateResource) apply(ctx context.Context, cert *client.Certificate, m *certificateModel) (diags diag.Diagnostics) {
	m.Status = types.StringValue(cert.Status)
	m.AutoRenew = types.BoolValue(cert.AutoRenew)
	m.RenewalCount = types.Int64Value(int64(cert.RenewalCount))
	m.FailureReason = types.StringPointerValue(cert.FailureReason)

	issued, err := fetchIssued(ctx, r.data.client, cert)
	if err != nil {
		diags.AddError(fmt.Sprintf("Could not read the chain for certificate %d", cert.ID), err.Error())
		return diags
	}
	if issued == nil {
		nullIfUnknown(m)
		return nil
	}
	m.CertPEM = types.StringValue(issued.certPEM)
	m.ChainPEM = types.StringValue(issued.chainPEM)
	m.FullchainPEM = types.StringValue(issued.fullchainPEM)
	if issued.expiresAt != nil {
		m.ExpiresAt = types.StringValue(issued.expiresAt.UTC().Format(time.RFC3339))
		m.ExpiresAtUnix = types.Int64Value(issued.expiresAt.Unix())
	}
	return nil
}

// issuedCert is the PEM material and expiry of an issued certificate.
type issuedCert struct {
	certPEM, chainPEM, fullchainPEM string
	expiresAt                       *time.Time
}

// fetchIssued reads the certificate in use, with its chain. It returns nil, nil
// when there is none. A renewal leaves the current certificate in place until
// the new one is issued.
func fetchIssued(ctx context.Context, c *client.Client, cert *client.Certificate) (*issuedCert, error) {
	if (cert.Status != client.StatusIssued && cert.Status != client.StatusRenewing) || cert.CrtPEM == nil {
		return nil, nil
	}
	chain, err := c.GetChain(ctx, cert.ID)
	if err != nil {
		return nil, err
	}
	issued := &issuedCert{
		certPEM:      *cert.CrtPEM,
		fullchainPEM: chain.FullChainPEM,
		expiresAt:    cert.ExpiresAt,
	}
	if cert.ChainPEM != nil {
		issued.chainPEM = *cert.ChainPEM
	}
	return issued, nil
}

// nullIfUnknown turns still-unknown computed values into nulls before state is saved.
func nullIfUnknown(m *certificateModel) {
	for _, s := range []*types.String{&m.CertPEM, &m.ChainPEM, &m.FullchainPEM, &m.ExpiresAt} {
		if s.IsUnknown() {
			*s = types.StringNull()
		}
	}
	if m.ExpiresAtUnix.IsUnknown() {
		m.ExpiresAtUnix = types.Int64Null()
	}
}
