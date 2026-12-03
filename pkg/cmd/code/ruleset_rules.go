package code

import (
	"fmt"
	"strings"
	"unicode"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

// ruleTypes are the rule type names of the API: GitHub's, except merge_request, which GitHub calls pull_request.
var ruleTypes = []string{"required_status_checks", "merge_request", "non_fast_forward", "deletion", "creation", "update", "merge_queue"}

// ruleTypeOf is the rule type a typed name means; GitHub's name for the review rule is taken as ours.
func ruleTypeOf(name string) string {
	if name == "pull_request" {
		name = "merge_request"
	}
	for _, t := range ruleTypes {
		if name == t {
			return t
		}
	}
	return ""
}

func ruleType(r *code.RulesetRule) string {
	switch r.GetRule().(type) {
	case *code.RulesetRule_RequiredStatusChecks:
		return "required_status_checks"
	case *code.RulesetRule_PullRequest, *code.RulesetRule_MergeRequest:
		return "merge_request"
	case *code.RulesetRule_NonFastForward:
		return "non_fast_forward"
	case *code.RulesetRule_Deletion:
		return "deletion"
	case *code.RulesetRule_Creation:
		return "creation"
	case *code.RulesetRule_Update:
		return "update"
	case *code.RulesetRule_MergeQueue:
		return "merge_queue"
	}
	return ""
}

// asSent moves a review rule read from a file under GitHub's name, pull_request, into the merge_request field. Every
// API reads that field and an older one drops the other (DEP-9590).
func asSent(r *code.Ruleset) {
	for _, rule := range r.GetRules() {
		if named, ok := rule.Rule.(*code.RulesetRule_PullRequest); ok {
			rule.Rule = &code.RulesetRule_MergeRequest{MergeRequest: named.PullRequest}
		}
	}
}

func withoutRule(rules []*code.RulesetRule, name string) []*code.RulesetRule {
	kept := make([]*code.RulesetRule, 0, len(rules))
	for _, r := range rules {
		if ruleType(r) != name {
			kept = append(kept, r)
		}
	}
	return kept
}

func findRule(rules []*code.RulesetRule, name string) *code.RulesetRule {
	for _, r := range rules {
		if ruleType(r) == name {
			return r
		}
	}
	return nil
}

// setRule replaces the rule of the same type in place, or appends it.
func setRule(rules []*code.RulesetRule, rule *code.RulesetRule) []*code.RulesetRule {
	for i, r := range rules {
		if ruleType(r) == ruleType(rule) {
			rules[i] = rule
			return rules
		}
	}
	return append(rules, rule)
}

func ownerBypass() *code.RulesetBypassActor {
	return &code.RulesetBypassActor{ActorType: code.RulesetBypassActor_ACTOR_TYPE_ORGANIZATION_ADMIN, BypassMode: code.RulesetBypassActor_BYPASS_MODE_ALWAYS}
}

// rulesetFlags are the flags create and edit share. A flag that was not passed leaves the ruleset as it is.
type rulesetFlags struct {
	file, name, enforcement               string
	include, exclude                      []string
	checks, jobs, agentChecks, reported   []string
	approvals                             uint32
	dismissStale, lastPush, threads       bool
	methods                               []string
	forcePush, deletion, creation, update bool
	mergeQueue, ownerBypass               bool
}

var presenceRules = []struct {
	flag, rule, usage string
	make              func() *code.RulesetRule
}{
	{"block-force-push", "non_fast_forward", "Refuse force pushes to the branch", func() *code.RulesetRule {
		return &code.RulesetRule{Rule: &code.RulesetRule_NonFastForward{NonFastForward: &code.NonFastForwardRule{}}}
	}},
	{"block-deletion", "deletion", "Refuse deleting the branch", func() *code.RulesetRule {
		return &code.RulesetRule{Rule: &code.RulesetRule_Deletion{Deletion: &code.DeletionRule{}}}
	}},
	{"block-creation", "creation", "Refuse creating a branch the ruleset applies to", func() *code.RulesetRule {
		return &code.RulesetRule{Rule: &code.RulesetRule_Creation{Creation: &code.CreationRule{}}}
	}},
	{"block-push", "update", "Refuse changing an existing branch, by push or merge, except by those who can bypass", func() *code.RulesetRule {
		return &code.RulesetRule{Rule: &code.RulesetRule_Update{Update: &code.UpdateRule{}}}
	}},
	{"require-merge-queue", "merge_queue", "Require merges to reach the branch through the merge queue", func() *code.RulesetRule {
		return &code.RulesetRule{Rule: &code.RulesetRule_MergeQueue{MergeQueue: &code.MergeQueueRule{}}}
	}},
}

var (
	checkFlags       = []string{"require-check", "require-job", "require-agent-check", "require-reported-check"}
	pullRequestFlags = []string{"required-approvals", "dismiss-stale-reviews", "require-last-push-approval", "require-thread-resolution", "allow-merge-method"}
)

func (f *rulesetFlags) register(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.StringVar(&f.file, "file", "", `Read the ruleset from a JSON file, as "view --output json" prints it ("-" reads standard input)`)
	flags.StringVar(&f.name, "name", "", "Ruleset name, shown wherever a rule refuses a change")
	flags.StringVar(&f.enforcement, "enforcement", "", "Whether the rules are enforced (active, disabled)")
	flags.StringArrayVar(&f.include, "include", nil, `Branch the ruleset applies to (repeatable: a full ref name such as refs/heads/main, a pattern such as "refs/heads/release/*", "~DEFAULT_BRANCH" or "~ALL")`)
	flags.StringArrayVar(&f.exclude, "exclude", nil, "Branch or pattern left out of the ruleset, in the form --include takes (repeatable)")
	flags.BoolVar(&f.ownerBypass, "owner-bypass", true, "Let organization owners go past the rules, on the record")
	flags.StringArrayVar(&f.checks, "require-check", nil, "Depot CI workflow that must pass, by workflow name (repeatable)")
	flags.StringArrayVar(&f.jobs, "require-job", nil, `Depot CI job that must pass, as "<workflow name> / <job name>" (repeatable)`)
	flags.StringArrayVar(&f.agentChecks, "require-agent-check", nil, "Agent check that must pass, by agent name (repeatable)")
	flags.StringArrayVar(&f.reported, "require-reported-check", nil, "Check reported to Depot from outside that must pass, by the name it is reported under (repeatable)")
	// Hidden until reported checks are open to customers (DEP-9546): until then every save naming one is refused.
	_ = flags.MarkHidden("require-reported-check")
	flags.Uint32Var(&f.approvals, "required-approvals", 0, "Approvals a merge request needs; the author's own does not count")
	flags.BoolVar(&f.dismissStale, "dismiss-stale-reviews", false, "Stop counting an approval when the source branch gets a new commit")
	flags.BoolVar(&f.lastPush, "require-last-push-approval", false, "Require the newest push to be approved by someone other than its pusher")
	flags.BoolVar(&f.threads, "require-thread-resolution", false, "Require every review thread to be resolved")
	flags.StringArrayVar(&f.methods, "allow-merge-method", nil, "Merge method allowed (repeatable: merge, squash; every method when omitted)")
	for _, p := range presenceRules {
		flags.BoolVar(f.presence(p.rule), p.flag, false, p.usage)
	}
}

func (f *rulesetFlags) presence(rule string) *bool {
	switch rule {
	case "non_fast_forward":
		return &f.forcePush
	case "deletion":
		return &f.deletion
	case "creation":
		return &f.creation
	case "update":
		return &f.update
	}
	return &f.mergeQueue
}

func anyChanged(cmd *cobra.Command, names ...string) bool {
	for _, name := range names {
		if cmd.Flags().Changed(name) {
			return true
		}
	}
	return false
}

// changed reports whether any ruleset flag was passed.
func (f *rulesetFlags) changed(cmd *cobra.Command) bool {
	names := append([]string{"file", "name", "enforcement", "include", "exclude", "owner-bypass"}, checkFlags...)
	names = append(names, pullRequestFlags...)
	for _, p := range presenceRules {
		names = append(names, p.flag)
	}
	return anyChanged(cmd, names...)
}

func nonBlank(flag string, values []string) error {
	for _, v := range values {
		if strings.TrimSpace(v) == "" {
			return fmt.Errorf("--%s must not be blank", flag)
		}
	}
	return nil
}

// build returns base, or the --file ruleset in its place, with every passed flag applied. base is not changed.
func (f *rulesetFlags) build(cmd *cobra.Command, base *code.Ruleset) (*code.Ruleset, error) {
	r := proto.Clone(base).(*code.Ruleset)
	if f.file != "" {
		fromFile, err := readRulesetFile(cmd, f.file)
		if err != nil {
			return nil, err
		}
		r = fromFile
	}
	asSent(r)
	if cmd.Flags().Changed("name") {
		r.Name = f.name
	}
	switch {
	case !cmd.Flags().Changed("enforcement"):
	case f.enforcement == "active":
		r.Enforcement = code.Ruleset_ENFORCEMENT_ACTIVE
	case f.enforcement == "disabled":
		r.Enforcement = code.Ruleset_ENFORCEMENT_DISABLED
	default:
		return nil, fmt.Errorf("--enforcement must be active or disabled")
	}
	if anyChanged(cmd, "include", "exclude") {
		if err := nonBlank("include", f.include); err != nil {
			return nil, err
		}
		if err := nonBlank("exclude", f.exclude); err != nil {
			return nil, err
		}
		refs := proto.Clone(r.GetConditions().GetRefName()).(*code.RulesetConditions_RefName)
		if refs == nil {
			refs = &code.RulesetConditions_RefName{}
		}
		if cmd.Flags().Changed("include") {
			refs.Include = f.include
		}
		if cmd.Flags().Changed("exclude") {
			refs.Exclude = f.exclude
		}
		r.Conditions = &code.RulesetConditions{RefName: refs}
	}
	if cmd.Flags().Changed("owner-bypass") {
		r.BypassActors = nil
		if f.ownerBypass {
			r.BypassActors = []*code.RulesetBypassActor{ownerBypass()}
		}
	}
	if anyChanged(cmd, checkFlags...) {
		rule, err := f.statusChecks(cmd, findRule(r.Rules, "required_status_checks").GetRequiredStatusChecks())
		if err != nil {
			return nil, err
		}
		r.Rules = setRule(r.Rules, &code.RulesetRule{Rule: &code.RulesetRule_RequiredStatusChecks{RequiredStatusChecks: rule}})
	}
	if anyChanged(cmd, pullRequestFlags...) {
		rule, err := f.pullRequest(cmd, findRule(r.Rules, "merge_request").GetMergeRequest())
		if err != nil {
			return nil, err
		}
		r.Rules = setRule(r.Rules, &code.RulesetRule{Rule: &code.RulesetRule_MergeRequest{MergeRequest: rule}})
	}
	for _, p := range presenceRules {
		if !cmd.Flags().Changed(p.flag) {
			continue
		}
		r.Rules = withoutRule(r.Rules, p.rule)
		if *f.presence(p.rule) {
			r.Rules = append(r.Rules, p.make())
		}
	}
	return r, nil
}

// checkSource is the source of a required check: one stored without a source is a workflow.
func checkSource(check *code.RequiredStatusChecksRule_StatusCheck) code.RequiredStatusChecksRule_StatusCheck_Source {
	if check.Source == code.RequiredStatusChecksRule_StatusCheck_SOURCE_UNSPECIFIED {
		return code.RequiredStatusChecksRule_StatusCheck_SOURCE_WORKFLOW
	}
	return check.Source
}

// reportedUnavailable names the cause when the API refuses a reported check: it takes that source only where reported checks are on.
func reportedUnavailable(err error, r *code.Ruleset) error {
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "has an unsupported source") {
		return err
	}
	for _, check := range findRule(r.Rules, "required_status_checks").GetRequiredStatusChecks().GetRequiredStatusChecks() {
		if check.Source == code.RequiredStatusChecksRule_StatusCheck_SOURCE_REPORTED && strings.Contains(err.Error(), fmt.Sprintf(`"%s" has an unsupported source`, check.Context)) {
			return fmt.Errorf("reported checks are not enabled for this organization, so a ruleset cannot require one; nothing was saved: %w", err)
		}
	}
	return err
}

// statusChecks replaces the checks of each source whose flag was passed and keeps the others.
func (f *rulesetFlags) statusChecks(cmd *cobra.Command, current *code.RequiredStatusChecksRule) (*code.RequiredStatusChecksRule, error) {
	rule := &code.RequiredStatusChecksRule{}
	if current != nil {
		rule = proto.Clone(current).(*code.RequiredStatusChecksRule)
	}
	for _, source := range []struct {
		flag   string
		names  []string
		source code.RequiredStatusChecksRule_StatusCheck_Source
	}{
		{"require-check", f.checks, code.RequiredStatusChecksRule_StatusCheck_SOURCE_WORKFLOW},
		{"require-job", f.jobs, code.RequiredStatusChecksRule_StatusCheck_SOURCE_JOB},
		{"require-agent-check", f.agentChecks, code.RequiredStatusChecksRule_StatusCheck_SOURCE_AGENT_CHECK},
		{"require-reported-check", f.reported, code.RequiredStatusChecksRule_StatusCheck_SOURCE_REPORTED},
	} {
		if !cmd.Flags().Changed(source.flag) {
			continue
		}
		if err := nonBlank(source.flag, source.names); err != nil {
			return nil, err
		}
		kept := rule.RequiredStatusChecks[:0:0]
		for _, check := range rule.RequiredStatusChecks {
			if checkSource(check) != source.source {
				kept = append(kept, check)
			}
		}
		for _, name := range source.names {
			kept = append(kept, &code.RequiredStatusChecksRule_StatusCheck{Context: name, Source: source.source})
		}
		rule.RequiredStatusChecks = kept
	}
	return rule, nil
}

func (f *rulesetFlags) pullRequest(cmd *cobra.Command, current *code.MergeRequestRule) (*code.MergeRequestRule, error) {
	rule := &code.MergeRequestRule{}
	if current != nil {
		rule = proto.Clone(current).(*code.MergeRequestRule)
	}
	flags := cmd.Flags()
	if flags.Changed("required-approvals") {
		rule.RequiredApprovingReviewCount = f.approvals
	}
	if flags.Changed("dismiss-stale-reviews") {
		rule.DismissStaleReviewsOnPush = f.dismissStale
	}
	if flags.Changed("require-last-push-approval") {
		rule.RequireLastPushApproval = f.lastPush
	}
	if flags.Changed("require-thread-resolution") {
		rule.RequiredReviewThreadResolution = f.threads
	}
	if flags.Changed("allow-merge-method") {
		rule.AllowedMergeMethods = nil
		for _, method := range f.methods {
			switch method {
			case "merge":
				rule.AllowedMergeMethods = append(rule.AllowedMergeMethods, code.MergeRequestRule_MERGE_METHOD_MERGE)
			case "squash":
				rule.AllowedMergeMethods = append(rule.AllowedMergeMethods, code.MergeRequestRule_MERGE_METHOD_SQUASH)
			default:
				return nil, fmt.Errorf("--allow-merge-method must be merge or squash")
			}
		}
	}
	return rule, nil
}

// clean replaces control and format characters, so a stored name cannot break or reorder a line.
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ' '
		}
		return r
	}, s)
}

func cleanAll(values []string) string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = clean(v)
	}
	return strings.Join(out, ", ")
}

func enforcement(r *code.Ruleset) string {
	if r.Enforcement == code.Ruleset_ENFORCEMENT_ACTIVE {
		return "active"
	}
	return "disabled"
}

func rulesetText(r *code.Ruleset) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s (%s)\nEnforcement: %s\n", clean(r.Name), clean(r.Id), enforcement(r))
	refs := r.GetConditions().GetRefName()
	fmt.Fprintf(&b, "Branches: %s", cleanAll(refs.GetInclude()))
	if len(refs.GetExclude()) > 0 {
		fmt.Fprintf(&b, " (except %s)", cleanAll(refs.GetExclude()))
	}
	bypass := "nobody"
	if len(r.BypassActors) > 0 {
		bypass = "organization owners, on the record"
	}
	fmt.Fprintf(&b, "\nBypass: %s\nRules:\n", bypass)
	for _, rule := range r.Rules {
		fmt.Fprintf(&b, "  %s%s\n", ruleType(rule), ruleDetail(rule))
	}
	return b.String()
}

func ruleDetail(rule *code.RulesetRule) string {
	var parts []string
	if checks := rule.GetRequiredStatusChecks(); checks != nil {
		for _, check := range checks.RequiredStatusChecks {
			kind := "workflow"
			switch check.Source {
			case code.RequiredStatusChecksRule_StatusCheck_SOURCE_JOB:
				kind = "job"
			case code.RequiredStatusChecksRule_StatusCheck_SOURCE_AGENT_CHECK:
				kind = "agent check"
			case code.RequiredStatusChecksRule_StatusCheck_SOURCE_REPORTED:
				kind = "reported check"
			}
			parts = append(parts, fmt.Sprintf("%s (%s)", clean(check.Context), kind))
		}
	}
	if pr := rule.GetMergeRequest(); pr != nil {
		approvals := fmt.Sprintf("%d approvals", pr.RequiredApprovingReviewCount)
		if pr.RequiredApprovingReviewCount == 1 {
			approvals = "1 approval"
		}
		parts = append(parts, approvals)
		for _, option := range []struct {
			on   bool
			text string
		}{
			{pr.DismissStaleReviewsOnPush, "dismiss stale reviews on push"},
			{pr.RequireLastPushApproval, "last push approved by someone else"},
			{pr.RequiredReviewThreadResolution, "review threads resolved"},
		} {
			if option.on {
				parts = append(parts, option.text)
			}
		}
		for _, method := range pr.AllowedMergeMethods {
			parts = append(parts, "allows "+strings.ToLower(strings.TrimPrefix(method.String(), "MERGE_METHOD_")))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, ", ")
}
