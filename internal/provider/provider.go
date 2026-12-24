package provider

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"github.com/krakenkey/terraform-provider-krakenkey/internal/client"
)

var _ provider.Provider = (*krakenkeyProvider)(nil)

type krakenkeyProvider struct {
	version string
	// pollInterval is how often create waits re-check a certificate. Tests shorten it.
	pollInterval time.Duration
}

// providerData is handed to every resource through Configure.
type providerData struct {
	client       *client.Client
	pollInterval time.Duration
	// acmeZone is the zone _acme-challenge CNAMEs point into.
	acmeZone string
}

type providerModel struct {
	APIKey   types.String `tfsdk:"api_key"`
	APIURL   types.String `tfsdk:"api_url"`
	ACMEZone types.String `tfsdk:"acme_zone"`
}

func New(version string) func() provider.Provider {
	return func() provider.Provider {
		return &krakenkeyProvider{version: version, pollInterval: 10 * time.Second}
	}
}

func (p *krakenkeyProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "krakenkey"
	resp.Version = p.version
}

func (p *krakenkeyProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Manage TLS certificates, domains and endpoint monitoring in KrakenKey.",
		Attributes: map[string]schema.Attribute{
			"api_key": schema.StringAttribute{
				Description: "KrakenKey API key (kk_...). Defaults to the KK_API_KEY environment variable.",
				Optional:    true,
				Sensitive:   true,
			},
			"api_url": schema.StringAttribute{
				Description: "KrakenKey API base URL. Defaults to KK_API_URL, then " + client.DefaultAPIURL + ".",
				Optional:    true,
			},
			"acme_zone": schema.StringAttribute{
				Description: "Zone that _acme-challenge CNAME records point into. Defaults to " + stagingACMEZone + " when api_url is " +
					"https://" + stagingAPIHost + ", otherwise " + defaultACMEZone + ". Set it for any other KrakenKey server.",
				Optional: true,
			},
		},
	}
}

func (p *krakenkeyProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Falling back to the environment here could reach another account.
	for name, value := range map[string]types.String{"api_key": cfg.APIKey, "api_url": cfg.APIURL} {
		if value.IsUnknown() {
			resp.Diagnostics.AddAttributeError(path.Root(name), "Unknown "+name,
				"The value depends on something Terraform only knows after an apply. Set it to a known value or a variable, "+
					"or apply what it depends on first with -target.")
		}
	}
	if resp.Diagnostics.HasError() {
		return
	}

	apiKey := os.Getenv("KK_API_KEY")
	if !cfg.APIKey.IsNull() {
		apiKey = cfg.APIKey.ValueString()
	}
	apiURL := os.Getenv("KK_API_URL")
	if !cfg.APIURL.IsNull() {
		apiURL = cfg.APIURL.ValueString()
	}
	// A key read from a file often ends in a newline.
	apiKey, apiURL = strings.TrimSpace(apiKey), strings.TrimSpace(apiURL)
	if apiURL != "" {
		if u, err := url.Parse(apiURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			resp.Diagnostics.AddAttributeError(path.Root("api_url"), "Invalid KrakenKey API URL",
				fmt.Sprintf("api_url (or KK_API_URL) must be a full URL such as %s.", client.DefaultAPIURL))
			return
		}
	}
	if apiKey == "" {
		resp.Diagnostics.AddAttributeError(path.Root("api_key"), "Missing KrakenKey API key",
			"Set api_key in the provider block or the KK_API_KEY environment variable.")
		return
	}

	data := &providerData{
		client:       client.New(apiURL, apiKey, "terraform-provider-krakenkey/"+p.version),
		pollInterval: p.pollInterval,
		acmeZone:     acmeZoneFor(apiURL, cfg.ACMEZone.ValueString()),
	}
	resp.ResourceData = data
	resp.DataSourceData = data
}

func (p *krakenkeyProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewCertificateResource,
		NewEndpointResource,
		NewEndpointRegionResource,
		NewAlertChannelResource,
		NewDomainResource,
		NewDomainVerificationResource,
	}
}

func (p *krakenkeyProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewCertificateDataSource,
		NewCertificatesDataSource,
		NewEndpointDataSource,
	}
}

// logGone records why a resource leaves the state on refresh, which Terraform
// itself only shows as a planned create.
func logGone(ctx context.Context, resourceType, id string) {
	tflog.Warn(ctx, "Resource no longer exists in KrakenKey; removing it from state", map[string]any{
		"resource": resourceType, "id": id,
	})
}
