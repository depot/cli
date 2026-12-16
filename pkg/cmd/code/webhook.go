package code

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"unicode"

	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/helpers"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
	"golang.org/x/term"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func newWebhook() *cobra.Command {
	cmd := &cobra.Command{
		Use: "webhook", Aliases: []string{"webhooks", "hook", "hooks"}, Short: "Manage webhooks",
		Long: `Manage the webhooks of a Depot Code repository or organization: URLs Depot sends an HTTP POST with a JSON body
to when an event a webhook subscribes to happens.

The repository is inferred from local Git remotes; pass --repo to name a Depot repository ID instead.
Pass --org-webhook to manage the organization's own webhooks, which receive the events of every repository.
Every command needs organization owner access.`,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newWebhookList(), newWebhookView(), newWebhookCreate(), newWebhookEdit(), newWebhookDelete(),
		newWebhookEvents(), newWebhookPing(), newWebhookDeliveries(), newWebhookDelivery(), newWebhookRedeliver())
	turnRefusals(cmd.Commands()...)
	return cmd
}

// webhookOptions takes the repository and output as rulesets do, or names the organization's own webhooks.
type webhookOptions struct {
	rulesetOptions
	orgHook bool
}

func (o *webhookOptions) flags(cmd *cobra.Command) {
	o.rulesetOptions.flags(cmd)
	cmd.Flags().BoolVar(&o.orgHook, "org-webhook", false, "Use the organization's own webhooks instead of a repository's")
	cmd.MarkFlagsMutuallyExclusive("repo", "org-webhook")
}

func (o *webhookOptions) authenticate(cmd *cobra.Command) error {
	if !o.orgHook {
		return o.rulesetOptions.authenticate(cmd)
	}
	// An empty repository ID names the organization's own webhooks.
	o.turnOK = true
	return o.readOptions.authenticate(cmd)
}

func (o *webhookOptions) call(cmd *cobra.Command, send func(repo string) error, nothing string) error {
	if err := o.authenticate(cmd); err != nil {
		return err
	}
	if err := send(o.repo); err != nil {
		if api.Unserved(err) {
			return fmt.Errorf("webhooks are not available to this organization; %s: %w", nothing, err)
		}
		return err
	}
	return nil
}

func argID(value, name string) (string, error) {
	id := strings.TrimSpace(value)
	if id == "" {
		return "", fmt.Errorf("%s must not be blank", name)
	}
	return id, nil
}

func newWebhookList() *cobra.Command {
	o := &webhookOptions{}
	cmd := &cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List webhooks", Args: cobra.NoArgs,
		Long: "List the webhooks of a repository, or the organization's own with --org-webhook, oldest first: ID, whether it is active, the outcome of its latest delivery, its events and its URL.",
		Example: `  # List the webhooks of the repository in this checkout
  depot code webhook list

  # List the organization's own webhooks as JSON
  depot code webhook list --org-webhook --output json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.call(cmd, func(repo string) error {
				res, err := api.NewWebhookClient().ListWebhooks(cmd.Context(), rulesetRequest(&o.rulesetOptions, &code.ListWebhooksRequest{RepositoryId: repo}))
				if err != nil {
					return err
				}
				var b strings.Builder
				for _, w := range res.Msg.Webhooks {
					fmt.Fprintf(&b, "%s\t%s\t%s\t%s\t%s%s\n", clean(w.Id), activeText(w.Active), outcomeText(w.LastDelivery), cleanAll(w.Events), clean(w.Url), managedText(w.ManagedBy, "\t"))
				}
				if len(res.Msg.Webhooks) == 0 && o.output != "json" {
					_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "No webhooks")
				}
				return o.write(cmd, res.Msg, b.String())
			}, "there are no webhooks to list")
		},
	}
	o.flags(cmd)
	return cmd
}

func newWebhookView() *cobra.Command {
	o := &webhookOptions{}
	cmd := &cobra.Command{Use: "view <webhook-id>", Aliases: []string{"show"}, Short: "Show a webhook", Args: cobra.ExactArgs(1),
		Example: `  # Show a webhook of the repository in this checkout
  depot code webhook view <webhook-id>

  # Show one of the organization's own webhooks
  depot code webhook view <webhook-id> --org-webhook`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := argID(args[0], "webhook ID")
			if err != nil {
				return err
			}
			return o.call(cmd, func(repo string) error {
				res, err := api.NewWebhookClient().GetWebhook(cmd.Context(), rulesetRequest(&o.rulesetOptions, &code.GetWebhookRequest{RepositoryId: repo, WebhookId: id}))
				if err != nil {
					return err
				}
				return o.write(cmd, res.Msg, webhookText(res.Msg.Webhook))
			}, "there is no webhook to show")
		},
	}
	o.flags(cmd)
	return cmd
}

// webhookFlags are the settings create and edit share.
type webhookFlags struct {
	url                   string
	events                []string
	allEvents, readSecret bool
}

// register adds the flags; create takes a URL and is active unless told otherwise, edit keeps what is not passed.
func (f *webhookFlags) register(cmd *cobra.Command, create bool) {
	if create {
		cmd.Flags().StringVar(&f.url, "url", "", "HTTPS URL to send events to (required)")
		cmd.Flags().Bool("active", true, "Whether Depot sends events to the webhook")
	} else {
		cmd.Flags().StringVar(&f.url, "url", "", "HTTPS URL to send events to")
		cmd.Flags().Bool("active", false, "Whether Depot sends events to the webhook; --active=false stops them")
	}
	cmd.Flags().StringArrayVar(&f.events, "event", nil, "Event to subscribe to, as \"depot code webhook events\" lists it (repeatable)")
	cmd.Flags().BoolVar(&f.allEvents, "all-events", false, "Subscribe to every event, including events added later")
	cmd.Flags().BoolVar(&f.readSecret, "secret-stdin", false, "Read the signing secret from standard input, or ask for it at a terminal")
	cmd.MarkFlagsMutuallyExclusive("event", "all-events")
}

// eventNames is what --event or --all-events asks for; nil when neither is given.
func (f *webhookFlags) eventNames() ([]string, error) {
	if f.allEvents {
		return []string{"*"}, nil
	}
	return f.events, nonBlank("event", f.events)
}

// secret reads the signing secret without echoing it, so it stays out of shell history and the terminal.
func (f *webhookFlags) secret(cmd *cobra.Command) (*string, error) {
	if !f.readSecret {
		return nil, nil
	}
	var secret string
	var err error
	if helpers.IsStdinTerminal() {
		_, _ = fmt.Fprint(cmd.ErrOrStderr(), "Webhook secret: ")
		var raw []byte
		raw, err = term.ReadPassword(int(os.Stdin.Fd()))
		_, _ = fmt.Fprintln(cmd.ErrOrStderr())
		secret = string(raw)
	} else {
		secret, err = helpers.SecretValueFromStdin()
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the secret: %w", err)
	}
	if secret == "" {
		return nil, fmt.Errorf("the secret must not be empty")
	}
	return &secret, nil
}

func activeFlag(cmd *cobra.Command) *bool {
	if !cmd.Flags().Changed("active") {
		return nil
	}
	active, _ := cmd.Flags().GetBool("active")
	return &active
}

func newWebhookCreate() *cobra.Command {
	o := &webhookOptions{}
	f := &webhookFlags{}
	cmd := &cobra.Command{Use: "create", Short: "Create a webhook", Args: cobra.NoArgs,
		Long: `Create a webhook. It subscribes to push events unless --event or --all-events says otherwise.
An active webhook is sent a ping when it is created.

Pass --secret-stdin to sign deliveries: the secret is read from standard input, or asked for at a terminal,
so it stays out of shell history. Depot never returns a secret.`,
		Example: `  # Send push events of the repository in this checkout to a URL
  depot code webhook create --url https://example.com/hooks/depot

  # Send merge request and push events, signed with a secret from a file
  depot code webhook create --url https://example.com/hooks/depot --event merge_request --event push --secret-stdin < secret.txt

  # Send every event of every repository in the organization, stored inactive
  depot code webhook create --org-webhook --url https://example.com/hooks/depot --all-events --active=false`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if strings.TrimSpace(f.url) == "" {
				return fmt.Errorf("--url is required")
			}
			events, err := f.eventNames()
			if err != nil {
				return err
			}
			secretRead, err := f.secret(cmd)
			if err != nil {
				return err
			}
			var secret string
			if secretRead != nil {
				secret = *secretRead
			}
			return o.call(cmd, func(repo string) error {
				res, err := api.NewWebhookClient().CreateWebhook(cmd.Context(), rulesetRequest(&o.rulesetOptions, &code.CreateWebhookRequest{
					RepositoryId: repo, Url: f.url, Secret: secret, Events: events, Active: activeFlag(cmd),
				}))
				if err != nil {
					return err
				}
				return o.write(cmd, res.Msg, "Created webhook "+clean(res.Msg.GetWebhook().GetId())+"\n"+webhookText(res.Msg.Webhook))
			}, "nothing was created")
		},
	}
	o.flags(cmd)
	f.register(cmd, true)
	return cmd
}

func newWebhookEdit() *cobra.Command {
	o := &webhookOptions{}
	f := &webhookFlags{}
	var removeSecret bool
	cmd := &cobra.Command{Use: "edit <webhook-id>", Aliases: []string{"update"}, Short: "Change a webhook", Args: cobra.ExactArgs(1),
		Long: `Change a webhook. Only what the flags name changes; --event and --all-events replace the events it subscribes to.
A webhook an app manages can only be changed by that app.`,
		Example: `  # Subscribe a webhook to push events only
  depot code webhook edit <webhook-id> --event push

  # Stop sending events to a webhook without deleting it
  depot code webhook edit <webhook-id> --active=false

  # Replace the signing secret
  printf '%s' "$WEBHOOK_SECRET" | depot code webhook edit <webhook-id> --secret-stdin`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := argID(args[0], "webhook ID")
			if err != nil {
				return err
			}
			req := &code.UpdateWebhookRequest{WebhookId: id, Active: activeFlag(cmd)}
			if cmd.Flags().Changed("url") {
				if strings.TrimSpace(f.url) == "" {
					return fmt.Errorf("--url must not be blank")
				}
				req.Url = &f.url
			}
			if cmd.Flags().Changed("all-events") && !f.allEvents {
				return fmt.Errorf("--all-events=false names no events; pass --event for each event to subscribe to instead")
			}
			if anyChanged(cmd, "event", "all-events") {
				names, err := f.eventNames()
				if err != nil {
					return err
				}
				req.Events = &code.UpdateWebhookRequest_Events{Names: names}
			}
			if removeSecret {
				req.Secret = proto.String("")
			} else if req.Secret, err = f.secret(cmd); err != nil {
				return err
			}
			// A flag set to false, such as --remove-secret=false, asks for no change.
			if req.Url == nil && req.Events == nil && req.Secret == nil && req.Active == nil {
				return fmt.Errorf("nothing to change: pass --url, --event, --all-events, --secret-stdin, --remove-secret or --active")
			}
			return o.call(cmd, func(repo string) error {
				req.RepositoryId = repo
				res, err := api.NewWebhookClient().UpdateWebhook(cmd.Context(), rulesetRequest(&o.rulesetOptions, req))
				if err != nil {
					return err
				}
				return o.write(cmd, res.Msg, "Updated webhook "+clean(id)+"\n"+webhookText(res.Msg.Webhook))
			}, "nothing was changed")
		},
	}
	o.flags(cmd)
	f.register(cmd, false)
	cmd.Flags().BoolVar(&removeSecret, "remove-secret", false, "Remove the signing secret and send unsigned deliveries")
	cmd.MarkFlagsMutuallyExclusive("secret-stdin", "remove-secret")
	return cmd
}

func newWebhookDelete() *cobra.Command {
	o := &webhookOptions{}
	cmd := &cobra.Command{Use: "delete <webhook-id>", Aliases: []string{"rm"}, Short: "Delete a webhook", Args: cobra.ExactArgs(1),
		Long: "Delete a webhook. Depot stops sending it events at once. To keep it and stop sending events, use `depot code webhook edit <webhook-id> --active=false`.",
		Example: `  # Delete a webhook of the repository in this checkout
  depot code webhook delete <webhook-id>

  # Delete one of the organization's own webhooks
  depot code webhook delete <webhook-id> --org-webhook`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := argID(args[0], "webhook ID")
			if err != nil {
				return err
			}
			return o.call(cmd, func(repo string) error {
				res, err := api.NewWebhookClient().DeleteWebhook(cmd.Context(), rulesetRequest(&o.rulesetOptions, &code.DeleteWebhookRequest{RepositoryId: repo, WebhookId: id}))
				if err != nil {
					return err
				}
				return o.write(cmd, res.Msg, "Deleted webhook "+clean(id)+"\n")
			}, "nothing was deleted")
		},
	}
	o.flags(cmd)
	return cmd
}

func newWebhookEvents() *cobra.Command {
	o := &webhookOptions{}
	cmd := &cobra.Command{Use: "events", Short: "List the events a webhook can subscribe to", Args: cobra.NoArgs,
		Long: "List the events a webhook can subscribe to, to pass to `create --event` and `edit --event`.",
		Example: `  # List the events a webhook of the repository in this checkout can subscribe to
  depot code webhook events

  # List the events an organization webhook can subscribe to
  depot code webhook events --org-webhook`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return o.call(cmd, func(repo string) error {
				res, err := api.NewWebhookClient().ListWebhookEvents(cmd.Context(), rulesetRequest(&o.rulesetOptions, &code.ListWebhookEventsRequest{RepositoryId: repo}))
				if err != nil {
					return err
				}
				var b strings.Builder
				for _, e := range res.Msg.Events {
					fmt.Fprintln(&b, clean(e.Name))
				}
				return o.write(cmd, res.Msg, b.String())
			}, "there are no events to list")
		},
	}
	o.flags(cmd)
	return cmd
}

func newWebhookPing() *cobra.Command {
	o := &webhookOptions{}
	cmd := &cobra.Command{Use: "ping <webhook-id>", Short: "Send a test ping to a webhook", Args: cobra.ExactArgs(1),
		Long: "Send a ping event to a webhook. The command returns before the delivery is made, and the ping is not retried; `depot code webhook delivery` shows how it went.",
		Example: `  # Send a ping to a webhook
  depot code webhook ping <webhook-id>

  # Send a ping to an organization webhook
  depot code webhook ping <webhook-id> --org-webhook`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := argID(args[0], "webhook ID")
			if err != nil {
				return err
			}
			return o.call(cmd, func(repo string) error {
				res, err := api.NewWebhookClient().PingWebhook(cmd.Context(), rulesetRequest(&o.rulesetOptions, &code.PingWebhookRequest{RepositoryId: repo, WebhookId: id}))
				if err != nil {
					return err
				}
				return o.write(cmd, res.Msg, fmt.Sprintf("Sent a ping to webhook %s as delivery %s\nSee how it went: depot code webhook delivery %[2]s --webhook %[1]s%[3]s\n",
					clean(id), clean(res.Msg.DeliveryId), o.scopeFlags()))
			}, "no ping was sent")
		},
	}
	o.flags(cmd)
	return cmd
}

func webhookFlag(cmd *cobra.Command, webhook *string) {
	cmd.Flags().StringVar(webhook, "webhook", "", "ID of the webhook the delivery was sent to (required)")
	_ = cmd.MarkFlagRequired("webhook")
}

// scopeFlags repeats the flags that chose the webhook, for a command the output suggests.
func (o *webhookOptions) scopeFlags() string {
	flags := " --repo " + clean(o.repo)
	if o.orgHook {
		flags = " --org-webhook"
	}
	if o.org != "" {
		flags += " --org " + clean(o.org)
	}
	return flags
}

func newWebhookDeliveries() *cobra.Command {
	o := &webhookOptions{}
	var limit uint32
	var page string
	var failed, succeeded bool
	cmd := &cobra.Command{Use: "deliveries <webhook-id>", Short: "List a webhook's recent deliveries", Args: cobra.ExactArgs(1),
		Long: `List a webhook's delivery attempts, newest first: delivery ID, attempt, event, outcome, duration and time.
Attempts are kept for 3 days. When there are more, the next page's token is printed to standard error;
pass it with --page-token to continue.`,
		Example: `  # List the latest failed deliveries
  depot code webhook deliveries <webhook-id> --failed

  # Continue to the next page
  depot code webhook deliveries <webhook-id> --page-token <token>`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := argID(args[0], "webhook ID")
			if err != nil {
				return err
			}
			if limit < 1 || limit > 100 {
				return fmt.Errorf("--limit must be between 1 and 100")
			}
			req := &code.ListWebhookDeliveriesRequest{WebhookId: id, PageSize: limit, PageToken: page}
			if failed || succeeded {
				req.Succeeded = &succeeded
			}
			return o.call(cmd, func(repo string) error {
				req.RepositoryId = repo
				res, err := api.NewWebhookClient().ListWebhookDeliveries(cmd.Context(), rulesetRequest(&o.rulesetOptions, req))
				if err != nil {
					return err
				}
				var b strings.Builder
				for _, d := range res.Msg.Deliveries {
					fmt.Fprintf(&b, "%s\t#%d\t%s\t%s\t%dms\t%s%s\n", clean(d.DeliveryId), d.Attempt, eventText(d), outcomeText(d.Outcome), d.DurationMs, timeText(d.DeliveredAt), deliveryNotes(d))
				}
				if o.output != "json" {
					if len(res.Msg.Deliveries) == 0 {
						_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "No deliveries")
					}
					if res.Msg.NextPageToken != "" {
						_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "More deliveries available; pass --page-token %s to continue.\n", clean(res.Msg.NextPageToken))
					}
				}
				return o.write(cmd, res.Msg, b.String())
			}, "there are no deliveries to list")
		},
	}
	o.flags(cmd)
	cmd.Flags().Uint32Var(&limit, "limit", 30, "Attempts per page (1–100)")
	cmd.Flags().StringVar(&page, "page-token", "", "Token of the page to list, from the previous page")
	cmd.Flags().BoolVar(&failed, "failed", false, "List only attempts that failed")
	cmd.Flags().BoolVar(&succeeded, "succeeded", false, "List only attempts that succeeded")
	cmd.MarkFlagsMutuallyExclusive("failed", "succeeded")
	return cmd
}

func newWebhookDelivery() *cobra.Command {
	o := &webhookOptions{}
	var attempt uint32
	var webhook string
	cmd := &cobra.Command{Use: "delivery <delivery-id>", Short: "Show one delivery with its request and response", Args: cobra.ExactArgs(1),
		Long: "Show one delivery attempt, the latest unless --attempt names another, with the headers and body Depot sent and the headers and body the URL answered with.",
		Example: `  # Show the latest attempt of a delivery
  depot code webhook delivery <delivery-id> --webhook <webhook-id>

  # Print the first attempt's request body
  depot code webhook delivery <delivery-id> --webhook <webhook-id> --attempt 1 --output json | jq -r .requestBody`,
		RunE: func(cmd *cobra.Command, args []string) error {
			delivery, err := argID(args[0], "delivery ID")
			if err != nil {
				return err
			}
			id, err := argID(webhook, "--webhook")
			if err != nil {
				return err
			}
			req := &code.GetWebhookDeliveryRequest{WebhookId: id, DeliveryId: delivery}
			if cmd.Flags().Changed("attempt") {
				if attempt < 1 {
					return fmt.Errorf("--attempt starts at 1")
				}
				req.Attempt = &attempt
			}
			return o.call(cmd, func(repo string) error {
				req.RepositoryId = repo
				res, err := api.NewWebhookClient().GetWebhookDelivery(cmd.Context(), rulesetRequest(&o.rulesetOptions, req))
				if err != nil {
					return err
				}
				return o.write(cmd, res.Msg, deliveryText(res.Msg))
			}, "there is no delivery to show")
		},
	}
	o.flags(cmd)
	cmd.Flags().Uint32Var(&attempt, "attempt", 0, "Attempt number (defaults to the latest)")
	webhookFlag(cmd, &webhook)
	return cmd
}

func newWebhookRedeliver() *cobra.Command {
	o := &webhookOptions{}
	var webhook string
	cmd := &cobra.Command{Use: "redeliver <delivery-id>", Short: "Send a past delivery again", Args: cobra.ExactArgs(1),
		Long: `Send a past delivery again, with the same delivery ID and body, as a new attempt marked as a redelivery.
The command returns before the attempt is made, and a redelivery is not retried. Deliveries older than 3 days,
and those of an inactive webhook, can't be redelivered.`,
		Example: `  # Send a failed delivery again
  depot code webhook redeliver <delivery-id> --webhook <webhook-id>

  # Send a delivery of an organization webhook again
  depot code webhook redeliver <delivery-id> --webhook <webhook-id> --org-webhook`,
		RunE: func(cmd *cobra.Command, args []string) error {
			delivery, err := argID(args[0], "delivery ID")
			if err != nil {
				return err
			}
			id, err := argID(webhook, "--webhook")
			if err != nil {
				return err
			}
			return o.call(cmd, func(repo string) error {
				res, err := api.NewWebhookClient().RedeliverWebhookDelivery(cmd.Context(), rulesetRequest(&o.rulesetOptions, &code.RedeliverWebhookDeliveryRequest{RepositoryId: repo, WebhookId: id, DeliveryId: delivery}))
				if err != nil {
					return err
				}
				return o.write(cmd, res.Msg, fmt.Sprintf("Redelivering %s to webhook %s as attempt %d\n", clean(res.Msg.DeliveryId), clean(id), res.Msg.Attempt))
			}, "nothing was redelivered")
		},
	}
	o.flags(cmd)
	webhookFlag(cmd, &webhook)
	return cmd
}

func activeText(active bool) string {
	if active {
		return "active"
	}
	return "inactive"
}

func outcomeText(o *code.WebhookDeliveryOutcome) string {
	switch {
	case o == nil:
		return "no deliveries"
	case o.Succeeded:
		return fmt.Sprintf("succeeded (%d)", o.StatusCode)
	case o.StatusCode != 0:
		return fmt.Sprintf("failed (%d, %s)", o.StatusCode, clean(o.FailureReason))
	}
	return fmt.Sprintf("failed (%s)", clean(o.FailureReason))
}

// managedText names the app that manages a webhook, after prefix; empty when no app does. An app's own webhook takes
// its URL and events from the app's registration, so the API returns neither.
func managedText(app *code.WebhookApp, prefix string) string {
	if app == nil {
		return ""
	}
	text := fmt.Sprintf("%sManaged by app %s (%s)", prefix, clean(app.Name), clean(app.Id))
	if app.Own {
		text += ": the app's own webhook, set by its registration"
	}
	return text
}

func eventText(d *code.WebhookDelivery) string {
	if d.Action == "" {
		return clean(d.Event)
	}
	return clean(d.Event) + "." + clean(d.Action)
}

func deliveryNotes(d *code.WebhookDelivery) string {
	var notes string
	if d.Redelivery {
		notes += "\tredelivery"
	}
	switch d.Retry {
	case code.WebhookDelivery_RETRY_SCHEDULED:
		notes += "\tretry scheduled"
	case code.WebhookDelivery_RETRY_EXHAUSTED:
		notes += "\tno retries left"
	}
	return notes
}

func timeText(t *timestamppb.Timestamp) string {
	if t == nil {
		return "-"
	}
	return t.AsTime().UTC().Format("2006-01-02 15:04:05 UTC")
}

func webhookText(w *code.Webhook) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Webhook %s\nURL: %s\n", clean(w.GetId()), clean(w.GetUrl()))
	if w.GetRepositoryId() == "" {
		b.WriteString("Scope: organization\n")
	} else {
		fmt.Fprintf(&b, "Repository: %s\n", clean(w.GetRepositoryId()))
	}
	secret := "none"
	if w.GetHasSecret() {
		secret = "set"
	}
	fmt.Fprintf(&b, "Events: %s\nStatus: %s\nSecret: %s\nLast delivery: %s\n", cleanAll(w.GetEvents()), activeText(w.GetActive()), secret, outcomeText(w.GetLastDelivery()))
	if app := w.GetManagedBy(); app != nil {
		fmt.Fprintf(&b, "%s\n", managedText(app, ""))
	}
	if c := w.GetCreator(); c != nil {
		fmt.Fprintf(&b, "Created by: %s\n", clean(c.DisplayName))
	}
	fmt.Fprintf(&b, "Created: %s\nUpdated: %s\n", timeText(w.GetCreatedAt()), timeText(w.GetUpdatedAt()))
	return b.String()
}

func deliveryText(r *code.GetWebhookDeliveryResponse) string {
	d := r.GetDelivery()
	var b strings.Builder
	fmt.Fprintf(&b, "Delivery %s, attempt %d%s\nEvent: %s\nRepository: %s\nOutcome: %s\nDuration: %dms\nDelivered: %s\n",
		clean(d.GetDeliveryId()), d.GetAttempt(), strings.ReplaceAll(deliveryNotes(d), "\t", ", "), eventText(d), clean(d.GetRepositoryId()), outcomeText(d.GetOutcome()), d.GetDurationMs(), timeText(d.GetDeliveredAt()))
	section := func(title string, headers map[string]string, body string, truncated bool) {
		fmt.Fprintf(&b, "\n%s headers:\n", title)
		names := make([]string, 0, len(headers))
		for name := range headers {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			fmt.Fprintf(&b, "  %s: %s\n", clean(name), clean(headers[name]))
		}
		fmt.Fprintf(&b, "\n%s body:\n%s\n", title, cleanBody(body))
		if truncated {
			b.WriteString("(cut at 16 KiB)\n")
		}
	}
	section("Request", r.GetRequestHeaders(), r.GetRequestBody(), false)
	section("Response", r.GetResponseHeaders(), r.GetResponseBody(), r.GetResponseBodyTruncated())
	return b.String()
}

// cleanBody keeps a body's lines and tabs but replaces the control characters that could drive the terminal.
func cleanBody(s string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.In(r, unicode.Cc, unicode.Cf) {
			return ' '
		}
		return r
	}, s)
}
