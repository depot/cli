package code

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/helpers"
	apps "github.com/depot/cli/pkg/proto/depot/code/apps/v1beta1"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

const maxAppIconBytes = 65535

// appFile is an app registration as a file holds it: what the registration form in the Depot dashboard holds.
type appFile struct {
	ID          string   `yaml:"id"`
	Name        string   `yaml:"name"`
	Visibility  string   `yaml:"visibility"`
	Website     string   `yaml:"website"`
	SetupURL    string   `yaml:"setup_url"`
	WebhookURL  string   `yaml:"webhook_url"`
	Permissions []string `yaml:"permissions"`
	Events      []string `yaml:"events"`
	// Icon is a path to a WebP file, relative to the app file. Unset keeps the app's icon; empty removes it.
	Icon *string `yaml:"icon"`

	icon []byte
}

func readAppFile(path string) (*appFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	app := &appFile{}
	decoder := yaml.NewDecoder(bytes.NewReader(raw))
	decoder.KnownFields(true)
	if err := decoder.Decode(app); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%s is empty", path)
		}
		// yaml names the Go type a key is missing from, which tells the reader nothing.
		return nil, fmt.Errorf("%s: %s", path, strings.ReplaceAll(err.Error(), " in type code.appFile", ""))
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: an app file holds one YAML document", path)
	}
	for _, required := range []struct{ key, value string }{
		{"id", app.ID}, {"name", app.Name}, {"visibility", app.Visibility},
		{"website", app.Website}, {"setup_url", app.SetupURL}, {"webhook_url", app.WebhookURL},
	} {
		if strings.TrimSpace(required.value) == "" {
			return nil, fmt.Errorf("%s: %s is required", path, required.key)
		}
	}
	if app.Visibility != "private" && app.Visibility != "public" {
		return nil, fmt.Errorf("%s: visibility must be private or public", path)
	}
	if len(app.Permissions) == 0 {
		return nil, fmt.Errorf("%s: permissions needs at least one permission", path)
	}
	if app.Icon != nil && *app.Icon != "" {
		iconPath := *app.Icon
		if !filepath.IsAbs(iconPath) {
			iconPath = filepath.Join(filepath.Dir(path), iconPath)
		}
		icon, err := os.ReadFile(iconPath)
		if err != nil {
			return nil, fmt.Errorf("icon: %w", err)
		}
		if len(icon) < 20 || string(icon[0:4]) != "RIFF" || string(icon[8:12]) != "WEBP" {
			return nil, fmt.Errorf("icon %s is not a WebP image; convert it first, for example with `cwebp -resize 256 256 icon.png -o icon.webp`", iconPath)
		}
		if len(icon) > maxAppIconBytes {
			return nil, fmt.Errorf("icon %s is %d bytes; the largest icon is %d bytes", iconPath, len(icon), maxAppIconBytes)
		}
		app.icon = icon
	}
	return app, nil
}

type appOptions struct {
	readOptions
	file string
}

func (o *appOptions) flags(cmd *cobra.Command) {
	o.readOptions.flags(cmd)
	cmd.Flags().StringVarP(&o.file, "file", "f", "", "App file to read (required)")
	_ = cmd.MarkFlagRequired("file")
}

// load reads the file before it asks for credentials, so a mistake in the file is reported without signing in.
func (o *appOptions) load(cmd *cobra.Command) (*appFile, error) {
	if o.output != "" && o.output != "json" {
		return nil, fmt.Errorf("unsupported output format: use json")
	}
	app, err := readAppFile(o.file)
	if err != nil {
		return nil, err
	}
	if helpers.OnlyATurnToken(o.token) {
		return nil, fmt.Errorf("app registration requires an organization owner's own credential: run `depot login`, or pass --token or set DEPOT_TOKEN to a personal API token")
	}
	if err := o.authenticate(cmd); err != nil {
		return nil, err
	}
	return app, nil
}

// appRefusal says what the API's refusal means for an owner at a terminal.
func appRefusal(err error, org, id string, registering bool) error {
	switch connect.CodeOf(err) {
	case connect.CodeUnauthenticated:
		return fmt.Errorf("%w\nApp registration takes a personal credential only: run `depot login`, or pass --token or set DEPOT_TOKEN to a personal API token. Organization tokens and CI tokens are refused", err)
	case connect.CodePermissionDenied:
		return fmt.Errorf("%w\nOnly an owner of organization %s can register or change its apps", err, org)
	case connect.CodeAlreadyExists:
		return fmt.Errorf("%w\nThe app ID %s is taken. To change an app this organization registered, run `depot code apps update`", err, id)
	case connect.CodeNotFound:
		if registering {
			return fmt.Errorf("%w\nApps are not available to organization %s", err, org)
		}
		return fmt.Errorf("%w\nOrganization %s has no app %s, or apps are not available to it. To register the app, run `depot code apps register`", err, org, id)
	case connect.CodeInvalidArgument:
		return fmt.Errorf("%w\nCheck the file: every URL is a public https URL, each permission and event is one the API offers, and each event has its permission", err)
	}
	return err
}

func appLinks(id string) (install, page string) {
	page = "https://depot.dev/orgs/_/code/apps/" + url.PathEscape(id)
	return page + "/install", page
}

func newApps() *cobra.Command {
	cmd := &cobra.Command{
		Use: "apps", Short: "Register and change apps", Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newAppsRegister(), newAppsUpdate())
	return cmd
}

const appFileHelp = `The file is YAML with these keys: id, name, visibility (private or public), website, setup_url,
webhook_url, permissions, events, and optionally icon, the path of a WebP image of at most 65,535 bytes,
relative to the file.

Requires an organization owner's own credential: the sign-in from ` + "`depot login`" + ` or a personal API token.
Organization tokens and CI tokens are refused.`

func newAppsRegister() *cobra.Command {
	o := &appOptions{}
	cmd := &cobra.Command{
		Use: "register", Short: "Register an app from a file",
		Long: `Register an app owned by the organization from an app file, and print its credentials and install link.

` + appFileHelp + `

The client secret and the webhook secret are printed once and cannot be read again; store them at once.
Registering installs nothing: an organization owner opens the install link to choose repositories and
accept the app's permissions.`,
		Example: `  # Register the app described in app.yaml in the current organization
  depot code apps register --file app.yaml

  # Choose the organization and keep the credentials out of the terminal
  depot code apps register --file app.yaml --org <org-id> --output json > credentials.json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, err := o.load(cmd)
			if err != nil {
				return err
			}
			response, err := api.NewAppRuntimeClient().RegisterApp(cmd.Context(), api.WithAuthentication(connect.NewRequest(&apps.RegisterAppRequest{
				OrgId: o.org, Id: app.ID, Name: app.Name, Visibility: app.Visibility, Website: app.Website,
				SetupUrl: app.SetupURL, WebhookUrl: app.WebhookURL, Permissions: app.Permissions, Events: app.Events, Icon: app.icon,
			}), o.token))
			if err != nil {
				return appRefusal(err, o.org, app.ID, true)
			}
			install, _ := appLinks(app.ID)
			out := cmd.OutOrStdout()
			if o.output == "json" {
				encoder := json.NewEncoder(out)
				encoder.SetIndent("", "  ")
				return encoder.Encode(struct {
					AppID         string `json:"appId"`
					ClientSecret  string `json:"clientSecret"`
					WebhookSecret string `json:"webhookSecret"`
					InstallURL    string `json:"installUrl"`
				}{response.Msg.GetAppId(), response.Msg.GetClientSecret(), response.Msg.GetWebhookSecret(), install})
			}
			_, err = fmt.Fprintf(out, `Registered app %s in organization %s

Client secret:  %s
Webhook secret: %s

These secrets are shown only now. Store them before you close this terminal.

Install link: %s
The app is not installed yet. An organization owner opens the install link, chooses repositories, and accepts the app's permissions.
`, response.Msg.GetAppId(), o.org, response.Msg.GetClientSecret(), response.Msg.GetWebhookSecret(), install)
			return err
		},
	}
	o.flags(cmd)
	return cmd
}

func newAppsUpdate() *cobra.Command {
	o := &appOptions{}
	cmd := &cobra.Command{
		Use: "update", Short: "Change a registered app to match a file",
		Long: `Change an app the organization registered so that it matches an app file. The app is the one the file's id names.

` + appFileHelp + `

The name, website and visibility change at once, and so do events and removed permissions. An added permission
or a changed setup or webhook URL makes a new manifest version: each installation keeps what its owner accepted
until an owner of its organization accepts the change in the Depot dashboard. This command never accepts for them.

Leave icon out of the file to keep the app's icon, or set it to "" to remove the icon. Credentials do not change
and are not printed.`,
		Example: `  # Change the app to match app.yaml
  depot code apps update --file app.yaml

  # Choose the organization, with scriptable output
  depot code apps update --file app.yaml --org <org-id> --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			app, err := o.load(cmd)
			if err != nil {
				return err
			}
			ctx, client := cmd.Context(), api.NewAppRuntimeClient()
			// An API from before GetApp still takes the update; only the comparison of versions is lost.
			var before *apps.GetAppResponse
			read, err := client.GetApp(ctx, api.WithAuthentication(connect.NewRequest(&apps.GetAppRequest{OrgId: o.org, AppId: app.ID}), o.token))
			if err == nil {
				before = read.Msg
			}
			if err != nil && !api.Unserved(err) {
				return appRefusal(err, o.org, app.ID, false)
			}
			details := &apps.UpdateAppRequest{OrgId: o.org, AppId: app.ID, Name: app.Name, Website: app.Website, Visibility: app.Visibility}
			if app.Icon != nil {
				details.Icon = app.icon
				if details.Icon == nil {
					details.Icon = []byte{}
				}
			}
			if _, err := client.UpdateApp(ctx, api.WithAuthentication(connect.NewRequest(details), o.token)); err != nil {
				return appRefusal(err, o.org, app.ID, false)
			}
			changed, err := client.UpdateAppManifest(ctx, api.WithAuthentication(connect.NewRequest(&apps.UpdateAppManifestRequest{
				OrgId: o.org, AppId: app.ID, Permissions: app.Permissions, Events: app.Events, SetupUrl: app.SetupURL, WebhookUrl: app.WebhookURL,
			}), o.token))
			if err != nil {
				return fmt.Errorf("the name, website, visibility and icon were saved, but the permissions, events and URLs were not: %w", appRefusal(err, o.org, app.ID, false))
			}
			version := changed.Msg.GetManifestVersion()
			result := struct {
				AppID           string `json:"appId"`
				ManifestVersion int32  `json:"manifestVersion"`
				PreviousVersion *int32 `json:"previousManifestVersion,omitempty"`
				ConsentRequired *bool  `json:"consentRequired,omitempty"`
				AppURL          string `json:"appUrl"`
			}{AppID: app.ID, ManifestVersion: version}
			_, result.AppURL = appLinks(app.ID)
			if before != nil {
				previous, rose := before.GetManifestVersion(), version > before.GetManifestVersion()
				result.PreviousVersion, result.ConsentRequired = &previous, &rose
			}
			out := cmd.OutOrStdout()
			if o.output == "json" {
				encoder := json.NewEncoder(out)
				encoder.SetIndent("", "  ")
				return encoder.Encode(result)
			}
			text := fmt.Sprintf("Updated app %s in organization %s\n", app.ID, o.org)
			switch {
			case before == nil:
				text += fmt.Sprintf("Manifest version: %d\nIf this added a permission or changed a URL, each installation keeps what its owner accepted until an owner of its organization accepts the change: %s\n", version, result.AppURL)
			case !*result.ConsentRequired:
				text += fmt.Sprintf("Manifest version: %d (unchanged). This update adds nothing for owners to accept. An installation that has not accepted an earlier change still waits for its owner: %s\n", version, result.AppURL)
			default:
				text += fmt.Sprintf("Manifest version: %d -> %d. A permission was added or a URL changed.\nEach installation keeps what its owner accepted until an owner of its organization accepts the change. An owner accepts it on the app's page: %s\n", *result.PreviousVersion, version, result.AppURL)
			}
			_, err = io.WriteString(out, text)
			return err
		},
	}
	o.flags(cmd)
	return cmd
}
