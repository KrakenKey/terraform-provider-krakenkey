package provider

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/krakenkey/terraform-provider-krakenkey/internal/client"
)

var (
	_ datasource.DataSource              = (*certificatesDataSource)(nil)
	_ datasource.DataSourceWithConfigure = (*certificatesDataSource)(nil)
)

func NewCertificatesDataSource() datasource.DataSource {
	return &certificatesDataSource{}
}

type certificatesDataSource struct {
	data *providerData
}

type certificatesDataModel struct {
	Domain       types.String           `tfsdk:"domain"`
	Statuses     types.Set              `tfsdk:"statuses"`
	Certificates []certificateListModel `tfsdk:"certificates"`
}

type certificateListModel struct {
	ID            types.String `tfsdk:"id"`
	Names         []string     `tfsdk:"names"`
	Status        types.String `tfsdk:"status"`
	AutoRenew     types.Bool   `tfsdk:"auto_renew"`
	ManagedBy     types.String `tfsdk:"managed_by"`
	ExpiresAt     types.String `tfsdk:"expires_at"`
	ExpiresAtUnix types.Int64  `tfsdk:"expires_at_unix"`
	RenewAfter    types.String `tfsdk:"renew_after"`
	RenewalCount  types.Int64  `tfsdk:"renewal_count"`
	FailureReason types.String `tfsdk:"failure_reason"`
}

func (d *certificatesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_certificates"
}

func (d *certificatesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	str := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Description: desc, Computed: true}
	}
	resp.Schema = schema.Schema{
		Description: "Lists the KrakenKey TLS certificates the API key can see, including those of other members of the organization. " +
			"No match is an empty list, not an error. Read the PEMs of one certificate with the krakenkey_certificate data source.",
		Attributes: map[string]schema.Attribute{
			"domain": schema.StringAttribute{
				Description: "Only certificates with at least one name that is this domain or is under it. " +
					"example.com matches example.com, www.example.com and *.example.com.",
				Optional:   true,
				Validators: []validator.String{domainHostnameValidator{}},
			},
			"statuses": schema.SetAttribute{
				Description: "Only certificates with one of these statuses: " + strings.Join(client.CertificateStatuses, ", ") + ". " +
					"A certificate is renewing, not issued, while a renewal runs or waits, and its current certificate stays valid. " +
					"Include both when a certificate must not drop out of the list during a renewal, for example under for_each.",
				ElementType: types.StringType,
				Optional:    true,
				Validators:  []validator.Set{setOneOf{allowed: client.CertificateStatuses, noun: "certificate status"}},
			},
			"certificates": schema.ListNestedAttribute{
				Description: "The matching certificates, ordered by ID.",
				Computed:    true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id": str("Certificate ID."),
						"names": schema.ListAttribute{
							Description: "DNS names on the certificate, in lowercase: the common name and SANs of its CSR, or the requested names while it waits for one.",
							Computed:    true,
							ElementType: types.StringType,
						},
						"status":     str(strings.Join(client.CertificateStatuses, ", ") + "."),
						"auto_renew": schema.BoolAttribute{Description: "Whether KrakenKey renews the certificate inside the plan's renewal window.", Computed: true},
						"managed_by": str("connector when a customer-hosted connector renews the certificate, otherwise null."),
						"expires_at": str("Expiry, RFC 3339. Null until the certificate is issued."),
						"expires_at_unix": schema.Int64Attribute{
							Description: "Expiry as a Unix timestamp.",
							Computed:    true,
						},
						"renew_after": str("When the certificate is due for renewal, RFC 3339."),
						"renewal_count": schema.Int64Attribute{
							Description: "Number of renewals so far.",
							Computed:    true,
						},
						"failure_reason": str("Why the last issuance or renewal failed, if it did."),
					},
				},
			},
		},
	}
}

func (d *certificatesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	data, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError("Unexpected provider data", fmt.Sprintf("got %T", req.ProviderData))
		return
	}
	d.data = data
}

func (d *certificatesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var m certificatesDataModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &m)...)
	var statuses []string
	resp.Diagnostics.Append(m.Statuses.ElementsAs(ctx, &statuses, false)...)
	if resp.Diagnostics.HasError() {
		return
	}
	certs, err := d.data.client.ListCertificates(ctx)
	if err != nil {
		resp.Diagnostics.AddError("Could not list certificates", err.Error())
		return
	}

	m.Certificates = []certificateListModel{}
	for _, cert := range certs {
		if !m.Statuses.IsNull() && !slices.Contains(statuses, cert.Status) {
			continue
		}
		names := cert.Names()
		if !m.Domain.IsNull() && !slices.ContainsFunc(names, func(name string) bool { return underDomain(name, m.Domain.ValueString()) }) {
			continue
		}
		item := certificateListModel{
			ID:            types.StringValue(strconv.Itoa(cert.ID)),
			Names:         names,
			Status:        types.StringValue(cert.Status),
			AutoRenew:     types.BoolValue(cert.AutoRenew),
			ManagedBy:     types.StringPointerValue(cert.ManagedBy),
			ExpiresAt:     timeString(cert.ExpiresAt),
			RenewAfter:    timeString(cert.RenewAfter),
			RenewalCount:  types.Int64Value(int64(cert.RenewalCount)),
			FailureReason: types.StringPointerValue(cert.FailureReason),
		}
		if cert.ExpiresAt != nil {
			item.ExpiresAtUnix = types.Int64Value(cert.ExpiresAt.Unix())
		}
		m.Certificates = append(m.Certificates, item)
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// underDomain reports whether name is domain or a name under it.
func underDomain(name, domain string) bool {
	return name == domain || strings.HasSuffix(name, "."+domain)
}

func timeString(t *time.Time) types.String {
	if t == nil {
		return types.StringNull()
	}
	return types.StringValue(t.UTC().Format(time.RFC3339))
}
