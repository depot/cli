package code

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/coderepo"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

const defaultBranchRef = "~DEFAULT_BRANCH"

// branchPatternHelp is how --include and --exclude name branches, as GitHub's rulesets do.
const branchPatternHelp = `--include and --exclude take full ref names (refs/heads/main), patterns, "~DEFAULT_BRANCH" or "~ALL".
A pattern is matched against the whole ref name, so it starts with refs/heads/. In it, * and ? match within one
part of the name and stop at a slash, [abc] matches one of the characters listed, and **/ stands for any number of
parts, none included. refs/heads/release/* covers release/1.0 and not release/1.0/hotfix; refs/heads/release/**/*
covers both. Quote patterns so the shell leaves them alone. A branch a ruleset both includes and excludes is left out.
` + "`depot code ruleset branches`" + ` lists the branches a pattern selects now, before anything is saved.`

func newRuleset() *cobra.Command {
	cmd := &cobra.Command{
		Use: "ruleset", Aliases: []string{"rulesets", "rs"}, Short: "Manage repository rulesets",
		Long: `Manage the rulesets of a Depot Code repository: named sets of rules that decide whether a change may reach a branch.
Field and rule names follow GitHub's repository rulesets.

The repository is inferred from local Git remotes; pass --repo to name a Depot repository ID instead.
Reading needs read access to the repository. Creating, editing and deleting need organization owner access.`,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newRulesetList(), newRulesetView(), newRulesetCreate(), newRulesetEdit(), newRulesetDelete(), newRulesetBranches(), newRulesetChecks())
	turnRefusals(cmd.Commands()...)
	return cmd
}

// rulesetOptions is readOptions plus the repository every ruleset call names.
type rulesetOptions struct {
	readOptions
	repo string
}

func (o *rulesetOptions) flags(cmd *cobra.Command) {
	o.readOptions.flags(cmd)
	cmd.Flags().StringVar(&o.repo, "repo", "", "Depot repository ID (inferred from Git remotes when omitted)")
}

func (o *rulesetOptions) authenticate(cmd *cobra.Command) error {
	if cmd.Flags().Changed("repo") && strings.TrimSpace(o.repo) == "" {
		return fmt.Errorf("--repo must not be blank; provide the Depot repository ID")
	}
	o.turnOK = true
	if err := o.readOptions.authenticate(cmd); err != nil {
		return err
	}
	if o.repo != "" {
		return nil
	}
	if o.turn {
		return fmt.Errorf("--repo is required in an agent session: pass the Depot repository ID from the repository list this session's Depot Code tools give")
	}
	repo, err := coderepo.Infer(cmd, o.org, o.token, "")
	o.repo = repo
	return err
}

func rulesetRequest[T any](o *rulesetOptions, message *T) *connect.Request[T] {
	return api.WithAuthenticationAndOrg(connect.NewRequest(message), o.token, o.org)
}

// rulesetsUnavailable says so when the API does not serve rulesets; nothing names what the command did not do.
func rulesetsUnavailable(err error, nothing string) error {
	if !api.Unserved(err) {
		return err
	}
	return fmt.Errorf("rulesets are not enabled for this organization; %s: %w", nothing, err)
}

func (o *rulesetOptions) write(cmd *cobra.Command, message proto.Message, text string) error {
	if o.output == "json" {
		data, err := (protojson.MarshalOptions{Indent: "  "}).Marshal(message)
		if err != nil {
			return err
		}
		text = string(data) + "\n"
	}
	_, err := io.WriteString(cmd.OutOrStdout(), text)
	return err
}

func rulesetID(args []string) (string, error) {
	id := strings.TrimSpace(args[0])
	if id == "" {
		return "", fmt.Errorf("ruleset ID must not be blank")
	}
	return id, nil
}

func newRulesetList() *cobra.Command {
	o := &rulesetOptions{}
	cmd := &cobra.Command{Use: "list", Aliases: []string{"ls"}, Short: "List the rulesets of a repository", Args: cobra.NoArgs,
		Long: "List every ruleset of a repository, oldest first: its ID, whether it is enforced, how many rules it holds and its name.",
		Example: `  # List the rulesets of the repository in this checkout
  depot code ruleset list

  # List another repository's rulesets as JSON
  depot code ruleset list --repo <repository-id> --output json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			res, err := api.NewRulesetClient().ListRepositoryRulesets(cmd.Context(), rulesetRequest(o, &code.ListRepositoryRulesetsRequest{RepositoryId: o.repo}))
			if err != nil {
				return rulesetsUnavailable(err, "there are no rulesets to list")
			}
			var b strings.Builder
			for _, r := range res.Msg.Rulesets {
				fmt.Fprintf(&b, "%s\t%s\t%d rules\t%s\n", clean(r.Id), enforcement(r), len(r.Rules), clean(r.Name))
			}
			if len(res.Msg.Rulesets) == 0 && o.output != "json" {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "No rulesets")
			}
			return o.write(cmd, res.Msg, b.String())
		},
	}
	o.flags(cmd)
	return cmd
}

func newRulesetView() *cobra.Command {
	o := &rulesetOptions{}
	cmd := &cobra.Command{Use: "view <ruleset-id>", Short: "Show a ruleset", Args: cobra.ExactArgs(1),
		Long: "Show one ruleset: its name, whether it is enforced, the branches it applies to, who may go past it and its rules.\nThe JSON output is the ruleset as `depot code ruleset create --file` and `edit --file` read it.",
		Example: `  # Show a ruleset
  depot code ruleset view <ruleset-id>

  # Save a ruleset to a file to edit and send back
  depot code ruleset view <ruleset-id> --output json > ruleset.json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := rulesetID(args)
			if err != nil {
				return err
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			ruleset, err := o.get(cmd, id)
			if err != nil {
				return rulesetsUnavailable(err, "there is no ruleset to show")
			}
			return o.write(cmd, ruleset, rulesetText(ruleset))
		},
	}
	o.flags(cmd)
	return cmd
}

func newRulesetBranches() *cobra.Command {
	o := &rulesetOptions{}
	var include, exclude []string
	cmd := &cobra.Command{Use: "branches [<ruleset-id>]", Short: "List the branches a ruleset or a pattern selects now", Args: cobra.MaximumNArgs(1),
		Long: `List the branches of a repository that a ruleset's conditions select now. Nothing is saved.
Name a ruleset to see what it covers, pass --include and --exclude to try patterns before saving them, or do both
to try a change to that ruleset: each flag given replaces that list of the ruleset.
At most 100 branches are listed; the count is of all of them.

` + branchPatternHelp,
		Example: `  # Which branches would this pattern cover?
  depot code ruleset branches --include "refs/heads/release/**/*" --exclude "refs/heads/release/next"

  # Which branches does a saved ruleset cover?
  depot code ruleset branches <ruleset-id>`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 && !anyChanged(cmd, "include", "exclude") {
				return fmt.Errorf("name a ruleset or pass --include or --exclude")
			}
			if err := errors.Join(nonBlank("include", include), nonBlank("exclude", exclude)); err != nil {
				return err
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			refs := &code.RulesetConditions_RefName{}
			if len(args) == 1 {
				id, err := rulesetID(args)
				if err != nil {
					return err
				}
				saved, err := o.get(cmd, id)
				if err != nil {
					return rulesetsUnavailable(err, "there is no ruleset to read")
				}
				if saved.GetConditions().GetRefName() != nil {
					refs = proto.Clone(saved.Conditions.RefName).(*code.RulesetConditions_RefName)
				}
			}
			if cmd.Flags().Changed("include") {
				refs.Include = include
			}
			if cmd.Flags().Changed("exclude") {
				refs.Exclude = exclude
			}
			res, err := api.NewRulesetClient().ListRulesetMatchingBranches(cmd.Context(), rulesetRequest(o, &code.ListRulesetMatchingBranchesRequest{
				RepositoryId: o.repo, Conditions: &code.RulesetConditions{RefName: refs},
			}))
			if err != nil {
				if api.Unserved(err) {
					return fmt.Errorf("this API cannot list the branches a ruleset selects, or rulesets are not enabled for this organization; nothing was listed: %w", err)
				}
				return err
			}
			var b strings.Builder
			for _, branch := range res.Msg.Branches {
				fmt.Fprintln(&b, clean(branch))
			}
			if o.output != "json" {
				note := fmt.Sprintf("%d branches selected", res.Msg.Total)
				if shown := len(res.Msg.Branches); int(res.Msg.Total) > shown {
					note += fmt.Sprintf(", the first %d shown", shown)
				}
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), note)
			}
			return o.write(cmd, res.Msg, b.String())
		},
	}
	o.flags(cmd)
	cmd.Flags().StringArrayVar(&include, "include", nil, `Branch or pattern to select (repeatable), in the form "depot code ruleset create --include" takes`)
	cmd.Flags().StringArrayVar(&exclude, "exclude", nil, "Branch or pattern to leave out (repeatable)")
	return cmd
}

func (o *rulesetOptions) get(cmd *cobra.Command, id string) (*code.Ruleset, error) {
	res, err := api.NewRulesetClient().GetRepositoryRuleset(cmd.Context(), rulesetRequest(o, &code.GetRepositoryRulesetRequest{RepositoryId: o.repo, RulesetId: id}))
	if err != nil {
		return nil, err
	}
	if res.Msg.Ruleset == nil || res.Msg.Ruleset.Id != id {
		return nil, fmt.Errorf("API returned no ruleset %s", id)
	}
	return res.Msg.Ruleset, nil
}

func newRulesetCreate() *cobra.Command {
	o := &rulesetOptions{}
	f := &rulesetFlags{}
	cmd := &cobra.Command{Use: "create", Short: "Create a ruleset", Args: cobra.NoArgs,
		Long: `Create a ruleset from flags, from a JSON file, or from a file with flags on top.

A new ruleset applies to the default branch unless --include names other branches, lets organization owners go past it
on the record unless --owner-bypass=false, and is stored disabled, refusing nothing, unless --enforcement active is set.
An owner's push past it is refused until they run it again as ` + "`git push -o confirm_bypass`" + `, unless
--confirm-push-bypass=false: then the push goes through without asking. Merging is not affected.
A ruleset from --file is stored disabled too, whatever the file says, and keeps the bypass the file gives it.
Store it disabled first, check the required check names against ` + "`depot code ruleset checks`" + `, which lists the
checks the repository ran lately, then enable it with ` + "`depot code ruleset edit <ruleset-id> --enforcement active`" + `.

A required check that has never run on a commit blocks every merge into the branch until it runs.

--require-merge-queue requires the merge queue with its default settings. Each --queue flag sets one of the settings,
and requires the merge queue too.

` + branchPatternHelp,
		Example: `  # Require the CI workflow and one approval on the default branch, enforced now
  depot code ruleset create --name "Protect main" --require-check CI --required-approvals 1 --enforcement active

  # Block force pushes and deletion of release branches, one level deep: release/1.0 but not release/1.0/hotfix
  depot code ruleset create --name Releases --include "refs/heads/release/*" --block-force-push --block-deletion

  # Every branch under release/ at any depth, except the ones under release/next/
  depot code ruleset create --name Releases --include "refs/heads/release/**/*" --exclude "refs/heads/release/next/**/*" --block-push

  # Require two approvals, one of them from a person, and count approvals from agents
  depot code ruleset create --name Reviewed --required-approvals 2 --required-approvals-from-people 1 --agents-can-approve

  # Block pushes to the default branch, and let an owner's push go past without asking for ` + "`-o confirm_bypass`" + `
  depot code ruleset create --name "Owners only" --block-push --confirm-push-bypass=false

  # Require the merge queue, squashing each entry and testing at most five at once
  depot code ruleset create --name Queued --require-merge-queue --queue-merge-method squash --queue-max-entries-to-build 5

  # Create a ruleset from a file written by ` + "`depot code ruleset view --output json`" + `
  depot code ruleset create --file ruleset.json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			base := &code.Ruleset{
				Target: code.Ruleset_TARGET_BRANCH, Enforcement: code.Ruleset_ENFORCEMENT_DISABLED,
				Conditions:   &code.RulesetConditions{RefName: &code.RulesetConditions_RefName{Include: []string{defaultBranchRef}}},
				BypassActors: []*code.RulesetBypassActor{ownerBypass()},
			}
			ruleset, err := f.build(cmd, base)
			if err != nil {
				return err
			}
			// A file replaces the base, so a copy of an enforced ruleset would be enforced at once; the defaults still hold.
			if f.file != "" {
				if !cmd.Flags().Changed("enforcement") {
					ruleset.Enforcement = code.Ruleset_ENFORCEMENT_DISABLED
				}
				if ruleset.Target == code.Ruleset_TARGET_UNSPECIFIED {
					ruleset.Target = base.Target
				}
				if len(ruleset.GetConditions().GetRefName().GetInclude()) == 0 {
					ruleset.Conditions = &code.RulesetConditions{RefName: &code.RulesetConditions_RefName{Include: []string{defaultBranchRef}, Exclude: ruleset.GetConditions().GetRefName().GetExclude()}}
				}
			}
			if err := confirmNeedsOwners(cmd, ruleset); err != nil {
				return err
			}
			if strings.TrimSpace(ruleset.Name) == "" {
				return fmt.Errorf("--name is required and must not be blank")
			}
			if len(ruleset.Rules) == 0 {
				return fmt.Errorf("a ruleset needs at least one rule; see the rule flags in --help")
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			res, err := api.NewRulesetClient().CreateRepositoryRuleset(cmd.Context(), rulesetRequest(o, &code.CreateRepositoryRulesetRequest{RepositoryId: o.repo, Ruleset: ruleset}))
			if err != nil {
				return rulesetsUnavailable(reportedUnavailable(err, ruleset), "nothing was created")
			}
			if res.Msg.Ruleset == nil || res.Msg.Ruleset.Id == "" {
				return fmt.Errorf("API did not confirm the ruleset; run `depot code ruleset list` before retrying")
			}
			return o.saved(cmd, res.Msg, res.Msg.Ruleset, res.Msg.Warnings, "Created")
		},
	}
	o.flags(cmd)
	f.register(cmd)
	return cmd
}

func newRulesetEdit() *cobra.Command {
	o := &rulesetOptions{}
	f := &rulesetFlags{}
	var remove []string
	cmd := &cobra.Command{Use: "edit <ruleset-id>", Short: "Change, enable or disable a ruleset", Args: cobra.ExactArgs(1),
		Long: `Change a ruleset. Only what the flags name changes; everything else is kept as stored.
A flag for a rule replaces that rule's setting, and --remove-rule drops a whole rule.
A --queue flag changes that one setting of the merge queue and keeps the others; where the ruleset does not require
the merge queue yet, it starts to, with the default for every setting no flag names.
With --file the file is the whole ruleset as it should be stored, and flags apply on top of it.
The file may leave out the approval options authorCanApprove, requiredApprovalsFromPeople, agentsCanApprove and
appsCanApprove, and requirePushBypassConfirmation: each one left out is kept as stored.

Disable a ruleset with --enforcement disabled: it stays stored and refuses nothing.

` + branchPatternHelp,
		Example: `  # Enforce a ruleset that was stored disabled
  depot code ruleset edit <ruleset-id> --enforcement active

  # Disable a ruleset without deleting it
  depot code ruleset edit <ruleset-id> --enforcement disabled

  # Require two approvals and stop requiring the merge queue
  depot code ruleset edit <ruleset-id> --required-approvals 2 --remove-rule merge_queue

  # Stop counting approvals from agents, and leave the other approval settings as they are
  depot code ruleset edit <ruleset-id> --agents-can-approve=false

  # Let an owner's push go past the ruleset without asking for ` + "`-o confirm_bypass`" + `
  depot code ruleset edit <ruleset-id> --confirm-push-bypass=false

  # Give required checks two hours on a queued entry, and leave the merge queue's other settings as they are
  depot code ruleset edit <ruleset-id> --queue-check-response-timeout-minutes 120`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := rulesetID(args)
			if err != nil {
				return err
			}
			for _, name := range remove {
				if ruleTypeOf(name) == "" {
					return fmt.Errorf("--remove-rule %q is not a rule type; use one of %s", name, strings.Join(ruleTypes, ", "))
				}
				if ruleTypeOf(name) == "merge_queue" && anyChanged(cmd, queueFlags()...) {
					return fmt.Errorf("--remove-rule merge_queue removes the merge queue rule, so it cannot be set with a --queue flag")
				}
			}
			if !f.changed(cmd) && len(remove) == 0 {
				return fmt.Errorf("nothing to change; pass at least one flag")
			}
			// Check the flags against an empty ruleset first, so a bad one costs no API call.
			ruleset, err := f.build(cmd, &code.Ruleset{})
			if err != nil {
				return err
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			// A file is the whole ruleset and is read once: standard input cannot be read again.
			if f.file == "" {
				current, err := o.get(cmd, id)
				if err != nil {
					return rulesetsUnavailable(err, "nothing was changed")
				}
				unsendOptions(current)
				if ruleset, err = f.build(cmd, current); err != nil {
					return err
				}
			}
			if err := confirmNeedsOwners(cmd, ruleset); err != nil {
				return err
			}
			for _, name := range remove {
				ruleset.Rules = withoutRule(ruleset.Rules, ruleTypeOf(name))
			}
			if len(ruleset.Rules) == 0 {
				return fmt.Errorf("a ruleset needs at least one rule; delete it with `depot code ruleset delete %s`, or disable it with --enforcement disabled", id)
			}
			res, err := api.NewRulesetClient().UpdateRepositoryRuleset(cmd.Context(), rulesetRequest(o, &code.UpdateRepositoryRulesetRequest{RepositoryId: o.repo, RulesetId: id, Ruleset: ruleset}))
			if err != nil {
				return rulesetsUnavailable(reportedUnavailable(err, ruleset), "nothing was changed")
			}
			if res.Msg.Ruleset == nil || res.Msg.Ruleset.Id != id {
				return fmt.Errorf("API did not confirm the change; run `depot code ruleset view %s` before retrying", id)
			}
			return o.saved(cmd, res.Msg, res.Msg.Ruleset, res.Msg.Warnings, "Updated")
		},
	}
	o.flags(cmd)
	f.register(cmd)
	cmd.Flags().StringArrayVar(&remove, "remove-rule", nil, "Remove a rule by type (repeatable: "+strings.Join(ruleTypes, ", ")+")")
	return cmd
}

// saved prints a stored ruleset, and on stderr what the caller should know about it before relying on it.
func (o *rulesetOptions) saved(cmd *cobra.Command, response proto.Message, r *code.Ruleset, warnings []*code.RulesetWarning, verb string) error {
	if r.Enforcement != code.Ruleset_ENFORCEMENT_ACTIVE {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "This ruleset is disabled and refuses nothing. Enforce it with `depot code ruleset edit %s --enforcement active`.\n", clean(r.Id))
	}
	if text := queueMethodBlocked(r); text != "" {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", text)
	}
	for _, w := range warnings {
		text := clean(w.GetMessage())
		if text == "" {
			text = strings.TrimSpace(strings.ReplaceAll(clean(w.GetReason()), "_", " ") + " " + clean(w.GetContext()))
		}
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: %s\n", text)
	}
	if err := o.write(cmd, response, fmt.Sprintf("%s ruleset %s\n%s", verb, clean(r.Id), rulesetText(r))); err != nil {
		return err
	}
	// The API always sends the setting back, so a response without it is from an API that dropped it.
	if cmd.Flags().Changed("confirm-push-bypass") && r.RequirePushBypassConfirmation == nil {
		return fmt.Errorf("ruleset %s was saved, but without --confirm-push-bypass: this API does not store that setting; do not run the command again", clean(r.Id))
	}
	return nil
}

func newRulesetDelete() *cobra.Command {
	o := &rulesetOptions{}
	cmd := &cobra.Command{Use: "delete <ruleset-id>", Aliases: []string{"rm"}, Short: "Delete a ruleset", Args: cobra.ExactArgs(1),
		Long: "Delete a ruleset. Its rules stop applying at once. To keep the ruleset and stop enforcing it, use `depot code ruleset edit <ruleset-id> --enforcement disabled`.",
		Example: `  # Delete a ruleset
  depot code ruleset delete <ruleset-id>

  # Delete a ruleset of another repository
  depot code ruleset delete <ruleset-id> --repo <repository-id>`,
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := rulesetID(args)
			if err != nil {
				return err
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			res, err := api.NewRulesetClient().DeleteRepositoryRuleset(cmd.Context(), rulesetRequest(o, &code.DeleteRepositoryRulesetRequest{RepositoryId: o.repo, RulesetId: id}))
			if err != nil {
				return rulesetsUnavailable(err, "nothing was deleted")
			}
			return o.write(cmd, res.Msg, fmt.Sprintf("Deleted ruleset %s\n", clean(id)))
		},
	}
	o.flags(cmd)
	return cmd
}

// readRulesetFile reads a ruleset as `view --output json` prints it; "-" is standard input.
func readRulesetFile(cmd *cobra.Command, path string) (*code.Ruleset, error) {
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(cmd.InOrStdin())
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read --file %q: %w", path, err)
	}
	ruleset := &code.Ruleset{}
	if err := protojson.Unmarshal(data, ruleset); err != nil {
		return nil, fmt.Errorf("--file %q is not a ruleset as `depot code ruleset view --output json` prints it: %w", path, err)
	}
	// A rule of a type this build does not know prints as {} and would be dropped by the save.
	names := map[bool]bool{}
	for i, rule := range ruleset.Rules {
		if ruleType(rule) == "" {
			return nil, fmt.Errorf("--file %q: rule %d has no type this version of the CLI knows; upgrade the CLI before saving this ruleset from a file", path, i+1)
		}
		if ruleType(rule) == "merge_request" {
			names[rule.GetPullRequest() != nil] = true
		}
	}
	if len(names) == 2 {
		return nil, fmt.Errorf("--file %q names the review rule as both mergeRequest and pullRequest; keep one", path)
	}
	return ruleset, nil
}
