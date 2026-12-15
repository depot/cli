package code

import (
	"bufio"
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
	// Icon is a path to a PNG, JPEG or WebP file, relative to the app file. Unset keeps the app's icon; empty removes it.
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
		icon, err := readAppIcon(iconPath)
		if err != nil {
			return nil, err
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
	return app, o.owner(cmd)
}

// owner resolves the caller's own credential; the agent turn's token is not one these commands send.
func (o *readOptions) owner(cmd *cobra.Command) error {
	if helpers.OnlyATurnToken(o.token) {
		return fmt.Errorf("app registration requires an organization owner's own credential: run `depot login`, or pass --token or set DEPOT_TOKEN to a personal API token")
	}
	return o.authenticate(cmd)
}

// appRefusal says what the API's refusal of register, update or delete means for an owner at a terminal.
func appRefusal(err error, org, id, verb string) error {
	switch connect.CodeOf(err) {
	case connect.CodeUnauthenticated:
		return fmt.Errorf("%w\nApp registration takes a personal credential only: run `depot login`, or pass --token or set DEPOT_TOKEN to a personal API token. Organization tokens and CI tokens are refused", err)
	case connect.CodePermissionDenied:
		return fmt.Errorf("%w\nOnly an owner of organization %s can register, change or delete its apps", err, org)
	case connect.CodeAlreadyExists:
		return fmt.Errorf("%w\nThe app ID %s is taken. To change an app this organization registered, run `depot code apps update`", err, id)
	case connect.CodeNotFound:
		switch verb {
		case "register":
			return fmt.Errorf("%w\nApps are not available to organization %s", err, org)
		case "update":
			return fmt.Errorf("%w\nOrganization %s has no app %s, or apps are not available to it. To register the app, run `depot code apps register`", err, org, id)
		}
		return fmt.Errorf("%w\nOrganization %s has no app %s, or apps are not available to it. Nothing was deleted", err, org, id)
	case connect.CodeInvalidArgument:
		if verb != "delete" {
			return fmt.Errorf("%w\nCheck the file: every URL is a public https URL, each permission and event is one the API offers, and each event has its permission", err)
		}
	}
	return err
}

func appLinks(id string) (install, page string) {
	page = "https://depot.dev/orgs/_/code/apps/" + url.PathEscape(id)
	return page + "/install", page
}

func newApps() *cobra.Command {
	cmd := &cobra.Command{
		Use: "apps", Short: "Register, change and delete apps", Hidden: true,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newAppsRegister(), newAppsUpdate(), newAppsDelete())
	return cmd
}

const appFileHelp = `The file is YAML with these keys: id, name, visibility (private or public), website, setup_url,
webhook_url, permissions, events, and optionally icon, the path of a PNG, JPEG or WebP image, relative to the
file. A PNG or JPEG is resized to 256 by 256 pixels; a WebP is sent as it is and can be at most 65,535 bytes.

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
				return appRefusal(err, o.org, app.ID, "register")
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
				return appRefusal(err, o.org, app.ID, "update")
			}
			details := &apps.UpdateAppRequest{OrgId: o.org, AppId: app.ID, Name: app.Name, Website: app.Website, Visibility: app.Visibility}
			if app.Icon != nil {
				details.Icon = app.icon
				if details.Icon == nil {
					details.Icon = []byte{}
				}
			}
			if _, err := client.UpdateApp(ctx, api.WithAuthentication(connect.NewRequest(details), o.token)); err != nil {
				return appRefusal(err, o.org, app.ID, "update")
			}
			changed, err := client.UpdateAppManifest(ctx, api.WithAuthentication(connect.NewRequest(&apps.UpdateAppManifestRequest{
				OrgId: o.org, AppId: app.ID, Permissions: app.Permissions, Events: app.Events, SetupUrl: app.SetupURL, WebhookUrl: app.WebhookURL,
			}), o.token))
			if err != nil {
				return fmt.Errorf("the name, website, visibility and icon were saved, but the permissions, events and URLs were not: %w", appRefusal(err, o.org, app.ID, "update"))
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

func newAppsDelete() *cobra.Command {
	o := &readOptions{}
	var yes bool
	cmd := &cobra.Command{
		Use: "delete <app-id>", Short: "Delete a registered app",
		Long: `Delete an app the organization registered. Deleting is permanent: the app's credentials stop working, and
its app ID can't be registered again. Comments and checks the app posted stay under its name.

The API refuses to delete an app while any organization has it installed. Uninstall it everywhere first.
The command shows the app and asks you to type its ID, unless --yes is set.

Requires an organization owner's own credential: the sign-in from ` + "`depot login`" + ` or a personal API token.
Organization tokens and CI tokens are refused.`,
		Example: `  # Delete an app after confirming its ID
  depot code apps delete <app-id>

  # Delete without a prompt, in a chosen organization
  depot code apps delete <app-id> --org <org-id> --yes`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			if id == "" {
				return fmt.Errorf("app ID must not be blank")
			}
			if err := o.owner(cmd); err != nil {
				return err
			}
			ctx, client := cmd.Context(), api.NewAppRuntimeClient()
			read, err := client.GetApp(ctx, api.WithAuthentication(connect.NewRequest(&apps.GetAppRequest{OrgId: o.org, AppId: id}), o.token))
			if api.Unserved(err) {
				return fmt.Errorf("this Depot API can't delete an app yet; delete it under Your apps in the Depot dashboard: %w", err)
			}
			if err != nil {
				return appRefusal(err, o.org, id, "delete")
			}
			if !yes {
				fmt.Fprintf(cmd.ErrOrStderr(), "Delete app %s (%s, %s) in organization %s? This is permanent, and the app ID can't be registered again.\nType the app ID to confirm: ", read.Msg.GetName(), id, read.Msg.GetVisibility(), o.org)
				typed, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if strings.TrimSpace(typed) != id {
					return fmt.Errorf("app %s was not deleted: the app ID was not confirmed. To delete without a prompt, pass --yes", id)
				}
			}
			if _, err := client.DeleteApp(ctx, api.WithAuthentication(connect.NewRequest(&apps.DeleteAppRequest{OrgId: o.org, AppId: id}), o.token)); err != nil {
				if connect.CodeOf(err) == connect.CodeFailedPrecondition {
					_, page := appLinks(id)
					return fmt.Errorf("%w\nApp %s was not deleted. An owner of each organization that installed it uninstalls it on the app's page, then you can delete it: %s\nAn uninstall finishes after Depot notifies the app, which can take a while", err, id, page)
				}
				return appRefusal(err, o.org, id, "delete")
			}
			out := cmd.OutOrStdout()
			if o.output == "json" {
				encoder := json.NewEncoder(out)
				encoder.SetIndent("", "  ")
				return encoder.Encode(struct {
					AppID   string `json:"appId"`
					Deleted bool   `json:"deleted"`
				}{id, true})
			}
			_, err = fmt.Fprintf(out, "Deleted app %s in organization %s\n", id, o.org)
			return err
		},
	}
	o.flags(cmd)
	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Delete without asking for confirmation")
	return cmd
}
