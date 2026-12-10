package checks

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/config"
	"github.com/depot/cli/pkg/helpers"
	checksv1 "github.com/depot/cli/pkg/proto/depot/checks/v1"
	"github.com/spf13/cobra"
)

type options struct {
	org, token, output string
}

func NewCmdChecks() *cobra.Command {
	o := &options{}
	cmd := &cobra.Command{
		Use: "checks", Short: "Manage Agent Checks and review agents",
		Long: "Manage Agent Checks and review agents. Run and retry queue an execution and return its IDs immediately.\nSuccessful reads exit 0 even when the inspected check failed or has blocking findings; command errors exit 1.",
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.PersistentFlags().StringVar(&o.org, "org", "", "Organization ID (defaults to the current organization)")
	cmd.PersistentFlags().StringVar(&o.token, "token", "", "Depot API token (or DEPOT_TOKEN)")
	cmd.PersistentFlags().StringVarP(&o.output, "output", "o", "text", "Output format: text or json (transcript also accepts jsonl)")
	cmd.AddCommand(newList(o), newGet(o), newAttempts(o), newRun(o), newRetry(o), newTranscript(o), newResolve(o, true), newResolve(o, false), newAgents(o))
	return cmd
}

// authenticateRead is authenticate for the read commands, which the API also takes a Dispatch turn's token on.
func (o *options) authenticateRead(cmd *cobra.Command) error {
	return o.authenticateWith(cmd, helpers.ResolveTurnReadAuth)
}

func (o *options) authenticate(cmd *cobra.Command) error {
	return o.authenticateWith(cmd, helpers.ResolveOrgAuth)
}

func (o *options) authenticateWith(cmd *cobra.Command, resolve func(context.Context, string) (string, error)) error {
	if o.output != "text" && o.output != "json" && !(cmd.Name() == "transcript" && o.output == "jsonl") {
		return fmt.Errorf("unsupported output format %q", o.output)
	}
	if o.org == "" {
		o.org = config.GetCurrentOrganization()
	}
	var err error
	o.token, err = resolve(cmd.Context(), o.token)
	if err != nil {
		return err
	}
	if o.token == "" {
		return fmt.Errorf("missing API token; pass --token or DEPOT_TOKEN, or run `depot login`")
	}
	return nil
}

func request[T any](o *options, msg *T) *connect.Request[T] {
	return api.WithAuthenticationAndOrg(connect.NewRequest(msg), o.token, o.org)
}

func (o *options) writeJSON(cmd *cobra.Command, value any) error {
	encoder := json.NewEncoder(cmd.OutOrStdout())
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func (o *options) inspectCommand(cmd *cobra.Command, id string) string {
	command := "depot checks get " + id
	if cmd.Flags().Changed("org") {
		command += " --org " + o.org
	}
	return command
}

func parseRepo(value string) (*checksv1.RepositorySelector, error) {
	forge, name, ok := strings.Cut(value, ":")
	if !ok || strings.TrimSpace(name) == "" || strings.TrimSpace(name) != name || strings.ContainsAny(name, "\r\n\t") {
		return nil, fmt.Errorf("repository must be <forge>:<name>, for example github:depot/api")
	}
	forge, err := parseForge(forge)
	if err != nil {
		return nil, err
	}
	return &checksv1.RepositorySelector{Forge: forge, Name: name}, nil
}

// forges lists each accepted forge name with the canonical name the API takes, which is also accepted.
var forges = []struct{ name, canonical string }{
	{"github", "github"},
	{"origin", "cursor-origin"},
	{"depot", "code"},
	{"entire", "entire"},
}

func parseForge(value string) (string, error) {
	for _, forge := range forges {
		if value == forge.name || value == forge.canonical {
			return forge.canonical, nil
		}
	}
	return "", fmt.Errorf("unsupported repository forge %q; use %s", value, forgeNames())
}

// forgeNames reads like "github, origin (cursor-origin), depot (code), or entire".
func forgeNames() string {
	names := make([]string, len(forges))
	for i, forge := range forges {
		names[i] = forge.name
		if forge.canonical != forge.name {
			names[i] += " (" + forge.canonical + ")"
		}
	}
	names[len(names)-1] = "or " + names[len(names)-1]
	return strings.Join(names, ", ")
}

// Only a not-found response permits probing the other identity type.
func selectAttempt(ctx context.Context, o *options, id string) (*checksv1.CheckAttempt, error) {
	client := api.NewCheckClient()
	check, err := client.GetCheck(ctx, request(o, &checksv1.GetCheckRequest{CheckId: id}))
	if err == nil {
		attempt := check.Msg.GetCheck().GetCurrentAttempt()
		if attempt == nil || attempt.Id == "" || attempt.CheckId == "" {
			return nil, fmt.Errorf("check %s has no execution attempt", id)
		}
		return attempt, nil
	}
	if connect.CodeOf(err) != connect.CodeNotFound {
		return nil, err
	}
	attempt, err := client.GetAttempt(ctx, request(o, &checksv1.GetAttemptRequest{AttemptId: id}))
	if err != nil {
		return nil, fmt.Errorf("get check or attempt %s: %w", id, err)
	}
	if attempt.Msg.Attempt == nil || attempt.Msg.Attempt.Id == "" || attempt.Msg.Attempt.CheckId == "" {
		return nil, fmt.Errorf("attempt %s has no parent check", id)
	}
	return attempt.Msg.Attempt, nil
}

type pagination struct {
	n     int
	token string
	seen  map[string]bool
}

func (p *pagination) flags(cmd *cobra.Command) {
	cmd.Flags().IntVarP(&p.n, "n", "n", 50, "Number of results to return")
}

func (p *pagination) validate() error {
	if p.n <= 0 {
		return fmt.Errorf("result limit (-n) must be greater than 0")
	}
	return nil
}

func (p *pagination) pageSize(count int) uint32 {
	return uint32(min(p.n-count, 100))
}

// Bind each continuation token to this traversal so a broken server cannot loop forever.
func (p *pagination) next(token string, count int) (bool, error) {
	if count >= p.n || token == "" {
		return false, nil
	}
	if p.seen[token] {
		return false, fmt.Errorf("API returned a repeated page token")
	}
	if p.seen == nil {
		p.seen = make(map[string]bool)
	}
	p.seen[token] = true
	p.token = token
	return true, nil
}
