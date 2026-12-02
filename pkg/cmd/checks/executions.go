package checks

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/depot/cli/pkg/api"
	checksv1 "github.com/depot/cli/pkg/proto/depot/checks/v1"
	codev1beta2 "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
)

func newList(o *options) *cobra.Command {
	p := &pagination{}
	req := &checksv1.ListChecksRequest{}
	var repo, forge, author string
	var roles []string
	cmd := &cobra.Command{
		Use: "list", Aliases: []string{"ls"}, Short: "List checks across review agents", Args: cobra.NoArgs,
		Long:    "List checks across review agents, following API pages internally up to the requested number of results (50 by default).",
		Example: "  depot checks list --repo depot/api --branch main\n  depot checks list --forge github --repo depot/api\n  depot checks list --repo depot:tools\n  depot checks list --author me --role authored,pushed\n  depot checks list --author github:@octocat\n  depot checks list --author member:<depot-user-id> --role ran\n  depot checks list --outcome failed -n 100 --output json",
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := p.validate(); err != nil {
				return err
			}
			var me bool
			if cmd.Flags().Changed("author") {
				var err error
				req.Person, me, err = parsePerson(author, roles)
				if err != nil {
					return err
				}
			} else if cmd.Flags().Changed("role") {
				return fmt.Errorf("--role requires --author")
			}
			if cmd.Flags().Changed("forge") {
				var err error
				req.Forge, err = parseForge(forge)
				if err != nil {
					return err
				}
			}
			if cmd.Flags().Changed("repo") {
				qualified := strings.Contains(repo, ":")
				selector := repo
				if !qualified {
					selector = "github:" + repo
				}
				var err error
				req.Repo, err = parseRepo(selector)
				if err != nil {
					return err
				}
				if !qualified {
					req.Repo.Forge = ""
				}
				if req.Forge != "" {
					if qualified && req.Repo.Forge != req.Forge {
						return fmt.Errorf("--forge conflicts with the forge in --repo")
					}
					req.Repo.Forge = req.Forge
				}
			}
			if req.Branch != "" && req.Repo == nil {
				return fmt.Errorf("--branch requires --repo")
			}
			if req.Outcome != "" && !slices.Contains([]string{"running", "done", "passed", "findings", "rejected", "resolved", "failed", "cancelled", "superseded"}, req.Outcome) {
				return fmt.Errorf("invalid --outcome %q", req.Outcome)
			}
			if err := o.authenticateRead(cmd); err != nil {
				return err
			}
			if me {
				var err error
				id, err := viewerID(cmd.Context(), o)
				if err != nil {
					return err
				}
				req.Person.Who = &checksv1.CheckPersonFilter_MemberId{MemberId: id}
			}
			client := api.NewCheckClient()
			result := &checksv1.ListChecksResponse{}
			for {
				req.PageSize, req.PageToken = p.pageSize(len(result.Checks)), p.token
				resp, err := client.ListChecks(cmd.Context(), request(o, req))
				if err != nil {
					return fmt.Errorf("failed to list checks: %w", err)
				}
				result.Checks = append(result.Checks, resp.Msg.Checks...)
				if len(result.Checks) > p.n {
					result.Checks = result.Checks[:p.n]
				}
				next, err := p.next(resp.Msg.NextPageToken, len(result.Checks))
				if err != nil {
					return err
				}
				if !next {
					break
				}
			}
			if o.output == "json" {
				checks := make([]checkJSON, 0, len(result.Checks))
				for _, check := range result.Checks {
					checks = append(checks, checkToJSON(check))
				}
				return o.writeJSON(cmd, checks)
			}
			attempts := make([]*checksv1.CheckAttempt, 0, len(result.Checks))
			for _, check := range result.Checks {
				attempts = append(attempts, check.CurrentAttempt)
			}
			return printAttempts(cmd, attempts)
		},
	}
	p.flags(cmd)
	cmd.Flags().StringVar(&req.AgentId, "agent", "", "Filter by review agent ID")
	cmd.Flags().StringVar(&repo, "repo", "", "Repository name across forges, or <forge>:<repository>")
	cmd.Flags().StringVar(&forge, "forge", "", "Repository forge: github, origin (cursor-origin), or depot (code)")
	cmd.Flags().StringVar(&req.Branch, "branch", "", "Exact branch name (requires --repo)")
	cmd.Flags().StringVar(&req.Sha, "sha", "", "Head or base commit SHA prefix")
	cmd.Flags().StringVar(&req.Outcome, "outcome", "", "Filter: running, done, passed, findings, rejected, resolved, failed, cancelled, superseded")
	cmd.Flags().StringVar(&req.Query, "query", "", "Search agent names, repositories, branches, and SHA prefixes")
	cmd.Flags().StringVar(&author, "author", "", "Filter by person: me, member:<depot-user-id>, <store>:<account> (store: depot_code, github, cursor_origin, entire), or github:@<login>")
	cmd.Flags().StringSliceVar(&roles, "role", nil, "Person's role: authored, pushed, ran (repeatable or comma-separated; requires --author)")
	return cmd
}

func parsePerson(author string, roles []string) (*checksv1.CheckPersonFilter, bool, error) {
	for _, role := range roles {
		if !slices.Contains([]string{"authored", "pushed", "ran"}, role) {
			return nil, false, fmt.Errorf("invalid --role %q; use authored, pushed, or ran", role)
		}
	}
	filter := &checksv1.CheckPersonFilter{Roles: roles}
	if author == "me" {
		return filter, true, nil
	}
	prefix, id, ok := strings.Cut(author, ":")
	valid := ok && id != "" && !strings.ContainsAny(id, " \r\n\t")
	switch {
	case valid && prefix == "member":
		filter.Who = &checksv1.CheckPersonFilter_MemberId{MemberId: id}
	case valid && prefix == "github" && strings.HasPrefix(id, "@") && len(id) > 1:
		filter.Who = &checksv1.CheckPersonFilter_Account{Account: &checksv1.CheckAccount{Store: prefix, Handle: id[1:]}}
	case valid && slices.Contains([]string{"depot_code", "github", "cursor_origin", "entire"}, prefix) && !strings.HasPrefix(id, "@"):
		filter.Who = &checksv1.CheckPersonFilter_Account{Account: &checksv1.CheckAccount{Store: prefix, Account: id}}
	default:
		return nil, false, fmt.Errorf("invalid --author %q; use me, member:<depot-user-id>, <store>:<account> (store: depot_code, github, cursor_origin, entire), or github:@<login>", author)
	}
	return filter, false, nil
}

// viewerID resolves the user as `depot mr viewer` does.
func viewerID(ctx context.Context, o *options) (string, error) {
	resp, err := api.NewMergeRequestClient().GetViewer(ctx, request(o, &codev1beta2.GetViewerRequest{}))
	if err != nil {
		return "", fmt.Errorf("failed to resolve --author me: %w", err)
	}
	viewer := resp.Msg.GetViewer()
	if viewer.GetId() == "" || viewer.GetKind() != codev1beta2.MergeRequestActor_KIND_USER {
		return "", fmt.Errorf("--author me needs a user token; pass --author member:<depot-user-id> instead")
	}
	if o.org != "" && resp.Msg.OrgId != o.org {
		return "", fmt.Errorf("--author me resolved a user from another organization")
	}
	return viewer.GetId(), nil
}

func newGet(o *options) *cobra.Command {
	return &cobra.Command{
		Use: "get <check-id | attempt-id>", Aliases: []string{"show"}, Short: "Show a check's latest attempt or an exact execution", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.authenticateRead(cmd); err != nil {
				return err
			}
			attempt, err := selectAttempt(cmd.Context(), o, args[0])
			if err != nil {
				return fmt.Errorf("failed to get check: %w", err)
			}
			if o.output == "json" {
				return o.writeJSON(cmd, attemptToJSON(attempt))
			}
			return printAttempt(cmd, attempt)
		},
	}
}

func newAttempts(o *options) *cobra.Command {
	p := &pagination{}
	cmd := &cobra.Command{
		Use: "attempts <check-id | attempt-id>", Short: "List execution history for a check", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := p.validate(); err != nil {
				return err
			}
			if err := o.authenticateRead(cmd); err != nil {
				return err
			}
			selected, err := selectAttempt(cmd.Context(), o, args[0])
			if err != nil {
				return fmt.Errorf("failed to list check attempts: %w", err)
			}
			result := &checksv1.ListAttemptsResponse{}
			client := api.NewCheckClient()
			for {
				resp, err := client.ListAttempts(cmd.Context(), request(o, &checksv1.ListAttemptsRequest{CheckId: selected.CheckId, PageSize: p.pageSize(len(result.Attempts)), PageToken: p.token}))
				if err != nil {
					return fmt.Errorf("failed to list check attempts: %w", err)
				}
				result.Attempts = append(result.Attempts, resp.Msg.Attempts...)
				if len(result.Attempts) > p.n {
					result.Attempts = result.Attempts[:p.n]
				}
				next, err := p.next(resp.Msg.NextPageToken, len(result.Attempts))
				if err != nil {
					return err
				}
				if !next {
					break
				}
			}
			if o.output == "json" {
				attempts := make([]*attemptJSON, 0, len(result.Attempts))
				for _, attempt := range result.Attempts {
					attempts = append(attempts, attemptToJSON(attempt))
				}
				return o.writeJSON(cmd, attempts)
			}
			return printAttempts(cmd, result.Attempts)
		},
	}
	p.flags(cmd)
	return cmd
}

func newRun(o *options) *cobra.Command {
	var repo, ref, commit, base, head string
	cmd := &cobra.Command{
		Use: "run <agent-id>", Short: "Queue a check without changing repository watches", Args: cobra.ExactArgs(1),
		Example: "  depot checks run <agent-id> --repo github:depot/api --ref main\n  depot checks run <agent-id> --repo code:tools --base main --head feature",
		RunE: func(cmd *cobra.Command, args []string) error {
			selector, err := parseRepo(repo)
			if err != nil {
				return err
			}
			req := &checksv1.RunCheckRequest{AgentId: args[0], Repo: selector}
			for name, dest := range map[string]**string{"ref": &req.Ref, "commit-sha": &req.CommitSha, "base": &req.Base, "head": &req.Head} {
				if cmd.Flags().Changed(name) {
					value, _ := cmd.Flags().GetString(name)
					if value == "" {
						return fmt.Errorf("--%s cannot be empty", name)
					}
					*dest = &value
				}
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			resp, err := api.NewCheckClient().RunCheck(cmd.Context(), request(o, req))
			if err != nil {
				return fmt.Errorf("failed to run check: %w", err)
			}
			if o.output == "json" {
				return o.writeJSON(cmd, resp.Msg)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Check:   %s\nAttempt: %s\nQueued. Inspect with: %s\n", resp.Msg.CheckId, resp.Msg.AttemptId, o.inspectCommand(cmd, resp.Msg.AttemptId))
			return err
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "Repository to review: <forge>:<name> (required; need not be watched)")
	cmd.Flags().StringVar(&ref, "ref", "", "Branch or tag (defaults to the default branch's HEAD)")
	cmd.Flags().StringVar(&commit, "commit-sha", "", "Full head commit SHA; may be combined with --ref for branch context")
	cmd.Flags().StringVar(&base, "base", "", "Comparison base ref or full SHA (defaults to head's first parent)")
	cmd.Flags().StringVar(&head, "head", "", "Comparison head ref or full SHA")
	cmd.MarkFlagsMutuallyExclusive("head", "ref")
	cmd.MarkFlagsMutuallyExclusive("head", "commit-sha")
	return cmd
}

func newRetry(o *options) *cobra.Command {
	return &cobra.Command{
		Use: "retry <check-id | attempt-id>", Short: "Retry a check whose current execution failed", Args: cobra.ExactArgs(1),
		Long: "Queue another attempt using the check's captured configuration and revisions. Only the current, execution-failed attempt is eligible.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			attempt, err := selectAttempt(cmd.Context(), o, args[0])
			if err != nil {
				return fmt.Errorf("failed to retry check: %w", err)
			}
			if !attempt.IsCurrent {
				return fmt.Errorf("attempt %s is superseded; inspect its current attempt with: %s", attempt.Id, o.inspectCommand(cmd, attempt.CheckId))
			}
			if attempt.Status != "failed" {
				return fmt.Errorf("only execution-failed checks can be retried (status: %s)", attempt.Status)
			}
			resp, err := api.NewCheckClient().RetryCheck(cmd.Context(), request(o, &checksv1.RetryCheckRequest{CheckId: attempt.CheckId}))
			if err != nil {
				return fmt.Errorf("failed to retry check: %w", err)
			}
			if o.output == "json" {
				return o.writeJSON(cmd, resp.Msg)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Check:   %s\nAttempt: %s\nQueued. Inspect with: %s\n", resp.Msg.CheckId, resp.Msg.AttemptId, o.inspectCommand(cmd, resp.Msg.AttemptId))
			return err
		},
	}
}

func newResolve(o *options, resolve bool) *cobra.Command {
	var indexes []uint
	var all bool
	name := "resolve"
	if !resolve {
		name = "unresolve"
	}
	cmd := &cobra.Command{
		Use: name + " <check-id | attempt-id>", Short: name + " selected findings on the current attempt", Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if all == (len(indexes) > 0) {
				return fmt.Errorf("supply either --finding <index> (repeatable) or --all")
			}
			findings := make([]uint32, 0, len(indexes))
			for _, index := range indexes {
				if uint64(index) > uint64(^uint32(0)) {
					return fmt.Errorf("finding index is out of range")
				}
				findings = append(findings, uint32(index))
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			attempt, err := selectAttempt(cmd.Context(), o, args[0])
			if err != nil {
				return fmt.Errorf("failed to %s findings: %w", name, err)
			}
			if !attempt.IsCurrent {
				return fmt.Errorf("attempt %s is superseded; historical findings cannot be changed; inspect its current attempt with: %s", attempt.Id, o.inspectCommand(cmd, attempt.CheckId))
			}
			client := api.NewCheckClient()
			var check *checksv1.Check
			if resolve {
				resp, err := client.ResolveFindings(cmd.Context(), request(o, &checksv1.ResolveFindingsRequest{CheckId: attempt.CheckId, AttemptId: attempt.Id, FindingIndexes: findings, All: all}))
				if err != nil {
					return fmt.Errorf("failed to resolve findings: %w", err)
				}
				check = resp.Msg.Check
			} else {
				resp, err := client.UnresolveFindings(cmd.Context(), request(o, &checksv1.UnresolveFindingsRequest{CheckId: attempt.CheckId, AttemptId: attempt.Id, FindingIndexes: findings, All: all}))
				if err != nil {
					return fmt.Errorf("failed to unresolve findings: %w", err)
				}
				check = resp.Msg.Check
			}
			if o.output == "json" {
				return o.writeJSON(cmd, checkToJSON(check))
			}
			return printAttempt(cmd, check.GetCurrentAttempt())
		},
	}
	cmd.Flags().UintSliceVar(&indexes, "finding", nil, "Original zero-based finding index (repeatable or comma-separated)")
	cmd.Flags().BoolVar(&all, "all", false, "Apply to all findings")
	return cmd
}
