package code

import (
	"fmt"
	"slices"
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
	approvals, fromPeople                 uint32
	dismissStale, lastPush, threads       bool
	authorApproves, agentsApprove         bool
	appsApprove                           bool
	methods                               []string
	forcePush, deletion, creation, update bool
	mergeQueue, ownerBypass, confirmPush  bool
	queueMethod, queueStrategy            string
	queueLimits                           [5]uint32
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

// queueLimits are the merge queue's numeric settings, with the API's ranges and the value an unset one takes.
var queueLimits = []struct {
	flag            string
	min, max, unset uint32
	usage           string
	field           func(*code.MergeQueueRule) **uint32
}{
	{"queue-max-entries-to-build", 0, 100, 0, "How many entries the merge queue tests at once (0 to 100; 0 means no limit, the default)",
		func(q *code.MergeQueueRule) **uint32 { return &q.MaxEntriesToBuild }},
	{"queue-min-entries-to-merge", 0, 100, 1, "Fewest entries the merge queue merges together (0 to 100; default 1)",
		func(q *code.MergeQueueRule) **uint32 { return &q.MinEntriesToMerge }},
	{"queue-max-entries-to-merge", 0, 100, 0, "Most entries the merge queue merges together (0 to 100; 0 means no limit, the default)",
		func(q *code.MergeQueueRule) **uint32 { return &q.MaxEntriesToMerge }},
	{"queue-min-entries-to-merge-wait-minutes", 0, 360, 0, "Minutes the merge queue waits for the fewest entries before merging fewer (0 to 360; default 0)",
		func(q *code.MergeQueueRule) **uint32 { return &q.MinEntriesToMergeWaitMinutes }},
	{"queue-check-response-timeout-minutes", 1, 360, 60, "Minutes a required check may take on a queued entry (1 to 360; default 60)",
		func(q *code.MergeQueueRule) **uint32 { return &q.CheckResponseTimeoutMinutes }},
}

var queueMethods = map[string]code.MergeQueueRule_MergeMethod{
	"merge": code.MergeQueueRule_MERGE_METHOD_MERGE, "squash": code.MergeQueueRule_MERGE_METHOD_SQUASH, "rebase": code.MergeQueueRule_MERGE_METHOD_REBASE,
}

var queueStrategies = map[string]code.MergeQueueRule_GroupingStrategy{
	"allgreen": code.MergeQueueRule_GROUPING_STRATEGY_ALLGREEN, "headgreen": code.MergeQueueRule_GROUPING_STRATEGY_HEADGREEN,
}

func queueFlags() []string {
	names := []string{"queue-merge-method", "queue-grouping-strategy"}
	for _, limit := range queueLimits {
		names = append(names, limit.flag)
	}
	return names
}

var (
	checkFlags       = []string{"require-check", "require-job", "require-agent-check", "require-reported-check"}
	pullRequestFlags = []string{"required-approvals", "dismiss-stale-reviews", "require-last-push-approval", "require-thread-resolution", "allow-merge-method",
		"required-approvals-from-people", "author-can-approve", "agents-can-approve", "apps-can-approve"}
)

func (f *rulesetFlags) register(cmd *cobra.Command) {
	flags := cmd.Flags()
	flags.StringVar(&f.file, "file", "", `Read the ruleset from a JSON file, as "view --output json" prints it ("-" reads standard input)`)
	flags.StringVar(&f.name, "name", "", "Ruleset name, shown wherever a rule refuses a change")
	flags.StringVar(&f.enforcement, "enforcement", "", "Whether the rules are enforced (active, disabled)")
	flags.StringArrayVar(&f.include, "include", nil, `Branch the ruleset applies to (repeatable: a full ref name such as refs/heads/main, a pattern such as "refs/heads/release/*", "~DEFAULT_BRANCH" or "~ALL")`)
	flags.StringArrayVar(&f.exclude, "exclude", nil, "Branch or pattern left out of the ruleset, in the form --include takes (repeatable)")
	flags.BoolVar(&f.ownerBypass, "owner-bypass", true, "Let organization owners go past the rules, on the record")
	flags.BoolVar(&f.confirmPush, "confirm-push-bypass", true, `Refuse an organization owner's push past the rules until it is run again as "git push -o confirm_bypass"`)
	flags.StringArrayVar(&f.checks, "require-check", nil, "Depot CI workflow that must pass, by workflow name (repeatable)")
	flags.StringArrayVar(&f.jobs, "require-job", nil, `Depot CI job that must pass, as "<workflow name> / <job name>" (repeatable)`)
	flags.StringArrayVar(&f.agentChecks, "require-agent-check", nil, "Agent check that must pass, by agent name (repeatable)")
	flags.StringArrayVar(&f.reported, "require-reported-check", nil, "Check reported by an installed app or an organization token that must pass, by check name (repeatable)")
	flags.Uint32Var(&f.approvals, "required-approvals", 0, "Approvals a merge request needs; the author's own counts only with --author-can-approve")
	flags.Uint32Var(&f.fromPeople, "required-approvals-from-people", 0, "Approvals, out of --required-approvals, that must come from people rather than agents or apps")
	flags.BoolVar(&f.authorApproves, "author-can-approve", false, "Count a person's approval of a merge request they or their agent opened")
	flags.BoolVar(&f.agentsApprove, "agents-can-approve", false, "Count an agent's approval of a merge request")
	flags.BoolVar(&f.appsApprove, "apps-can-approve", false, "Count an installed app's approval of a merge request")
	flags.BoolVar(&f.dismissStale, "dismiss-stale-reviews", false, "Stop counting an approval when the source branch gets a new commit")
	flags.BoolVar(&f.lastPush, "require-last-push-approval", false, "Require the newest push to be approved by someone other than its pusher")
	flags.BoolVar(&f.threads, "require-thread-resolution", false, "Require every review thread to be resolved")
	flags.StringArrayVar(&f.methods, "allow-merge-method", nil, "Merge method allowed (repeatable: merge, squash, rebase; every method when omitted)")
	for _, p := range presenceRules {
		flags.BoolVar(f.presence(p.rule), p.flag, false, p.usage)
	}
	flags.StringVar(&f.queueMethod, "queue-merge-method", "", "How the merge queue merges each entry (merge, squash, rebase; default merge)")
	flags.StringVar(&f.queueStrategy, "queue-grouping-strategy", "", "Which entries of a merge queue group must pass to merge: allgreen for every entry, headgreen for only the last (default allgreen)")
	for i, limit := range queueLimits {
		flags.Uint32Var(&f.queueLimits[i], limit.flag, 0, limit.usage)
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
	names := append([]string{"file", "name", "enforcement", "include", "exclude", "owner-bypass", "confirm-push-bypass"}, checkFlags...)
	names = append(names, pullRequestFlags...)
	for _, p := range presenceRules {
		names = append(names, p.flag)
	}
	names = append(names, queueFlags()...)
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
	if cmd.Flags().Changed("confirm-push-bypass") {
		if cmd.Flags().Changed("owner-bypass") && !f.ownerBypass {
			return nil, fmt.Errorf("--confirm-push-bypass only applies while organization owners can bypass the ruleset, so it cannot be set with --owner-bypass=false")
		}
		r.RequirePushBypassConfirmation = proto.Bool(f.confirmPush)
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
		// A rule already there is kept as stored: the merge queue's carries its settings.
		switch {
		case !*f.presence(p.rule):
			r.Rules = withoutRule(r.Rules, p.rule)
		case findRule(r.Rules, p.rule) == nil:
			r.Rules = append(r.Rules, p.make())
		}
	}
	if anyChanged(cmd, queueFlags()...) {
		if cmd.Flags().Changed("require-merge-queue") && !f.mergeQueue {
			return nil, fmt.Errorf("--require-merge-queue=false removes the merge queue rule, so it cannot be set with a --queue flag")
		}
		rule, err := f.queue(cmd, findRule(r.Rules, "merge_queue").GetMergeQueue())
		if err != nil {
			return nil, err
		}
		r.Rules = setRule(r.Rules, &code.RulesetRule{Rule: &code.RulesetRule_MergeQueue{MergeQueue: rule}})
	}
	return r, nil
}

// queue applies the merge queue flags that were passed and keeps every other setting as current has it. The API
// reads a setting a save leaves out as its default, so the kept ones are sent back.
func (f *rulesetFlags) queue(cmd *cobra.Command, current *code.MergeQueueRule) (*code.MergeQueueRule, error) {
	rule := &code.MergeQueueRule{}
	if current != nil {
		rule = proto.Clone(current).(*code.MergeQueueRule)
	}
	flags := cmd.Flags()
	if flags.Changed("queue-merge-method") {
		method, ok := queueMethods[f.queueMethod]
		if !ok {
			return nil, fmt.Errorf("--queue-merge-method must be merge, squash or rebase")
		}
		rule.MergeMethod = method
	}
	if flags.Changed("queue-grouping-strategy") {
		strategy, ok := queueStrategies[f.queueStrategy]
		if !ok {
			return nil, fmt.Errorf("--queue-grouping-strategy must be allgreen or headgreen")
		}
		rule.GroupingStrategy = strategy
	}
	for i, limit := range queueLimits {
		if !flags.Changed(limit.flag) {
			continue
		}
		if value := f.queueLimits[i]; value < limit.min || value > limit.max {
			return nil, fmt.Errorf("--%s must be %d to %d, not %d", limit.flag, limit.min, limit.max, value)
		}
		*limit.field(rule) = proto.Uint32(f.queueLimits[i])
	}
	// Checked against the stored one when a flag names only the other; an unset fewest is 1 and an unset most is no limit.
	fewest, most := uint32(1), rule.GetMaxEntriesToMerge()
	if rule.MinEntriesToMerge != nil {
		fewest = *rule.MinEntriesToMerge
	}
	if anyChanged(cmd, "queue-min-entries-to-merge", "queue-max-entries-to-merge") && most > 0 && fewest > most {
		return nil, fmt.Errorf("--queue-min-entries-to-merge is %d, which is more than --queue-max-entries-to-merge, %d; the fewest entries to merge together cannot exceed the most", fewest, most)
	}
	return rule, nil
}

// queueMethodBlocked is the warning for a merge queue whose merge method the ruleset's review rule does not allow,
// and for a ruleset that allows only rebase without the queue, the one thing that merges with rebase. Otherwise "".
func queueMethodBlocked(r *code.Ruleset) string {
	queue, allowed := findRule(r.GetRules(), "merge_queue").GetMergeQueue(), findRule(r.GetRules(), "merge_request").GetMergeRequest().GetAllowedMergeMethods()
	if queue == nil && len(allowed) > 0 && !slices.ContainsFunc(allowed, func(m code.MergeRequestRule_MergeMethod) bool { return m != code.MergeRequestRule_MERGE_METHOD_REBASE }) {
		return "this ruleset only allows rebase, and only the merge queue merges with rebase, so no merge request can merge; require the merge queue with --require-merge-queue or allow merge or squash"
	}
	if queue == nil || len(allowed) == 0 {
		return ""
	}
	method := max(queue.MergeMethod, code.MergeQueueRule_MERGE_METHOD_MERGE)
	var names []string
	for _, a := range allowed {
		if int32(a) == int32(method) {
			return ""
		}
		names = append(names, strings.ToLower(strings.TrimPrefix(a.String(), "MERGE_METHOD_")))
	}
	return fmt.Sprintf("this ruleset only allows %s, so it can block merges the merge queue makes with %s; allow it with --allow-merge-method or change --queue-merge-method",
		strings.Join(names, " and "), strings.ToLower(strings.TrimPrefix(method.String(), "MERGE_METHOD_")))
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
		if f.approvals > 10 {
			return nil, fmt.Errorf("--required-approvals must be 0 to 10, not %d", f.approvals)
		}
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
	if flags.Changed("required-approvals-from-people") {
		rule.RequiredApprovalsFromPeople = proto.Uint32(f.fromPeople)
	}
	if flags.Changed("author-can-approve") {
		rule.AuthorCanApprove = proto.Bool(f.authorApproves)
	}
	if flags.Changed("agents-can-approve") {
		rule.AgentsCanApprove = proto.Bool(f.agentsApprove)
	}
	if flags.Changed("apps-can-approve") {
		rule.AppsCanApprove = proto.Bool(f.appsApprove)
	}
	if flags.Changed("allow-merge-method") {
		rule.AllowedMergeMethods = nil
		for _, method := range f.methods {
			switch method {
			case "merge":
				rule.AllowedMergeMethods = append(rule.AllowedMergeMethods, code.MergeRequestRule_MERGE_METHOD_MERGE)
			case "squash":
				rule.AllowedMergeMethods = append(rule.AllowedMergeMethods, code.MergeRequestRule_MERGE_METHOD_SQUASH)
			case "rebase":
				rule.AllowedMergeMethods = append(rule.AllowedMergeMethods, code.MergeRequestRule_MERGE_METHOD_REBASE)
			default:
				return nil, fmt.Errorf("--allow-merge-method must be merge, squash or rebase")
			}
		}
	}
	return rule, nil
}

// unsendOptions clears the push confirmation and the four approval options of a ruleset that was read, so a save
// sends only the ones its flags name: the API keeps an option a save leaves out.
func unsendOptions(r *code.Ruleset) {
	r.RequirePushBypassConfirmation = nil
	rule := findRule(r.GetRules(), "merge_request").GetMergeRequest()
	if rule == nil {
		return
	}
	rule.RequiredApprovalsFromPeople, rule.AuthorCanApprove, rule.AgentsCanApprove, rule.AppsCanApprove = nil, nil, nil, nil
}

// confirmNeedsOwners refuses --confirm-push-bypass on a ruleset nobody can go past: the API stores the setting with
// the owners' bypass and would drop it.
func confirmNeedsOwners(cmd *cobra.Command, r *code.Ruleset) error {
	if cmd.Flags().Changed("confirm-push-bypass") && len(r.GetBypassActors()) == 0 {
		return fmt.Errorf("--confirm-push-bypass only applies while organization owners can bypass the ruleset, and nobody can bypass this one; pass --owner-bypass with it")
	}
	return nil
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
		// An API from before the setting does not send it, and nothing is printed for it.
		if r.RequirePushBypassConfirmation != nil {
			bypass += map[bool]string{true: "; a push needs `git push -o confirm_bypass`", false: "; a push goes through without asking"}[r.GetRequirePushBypassConfirmation()]
		}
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
		// An API from before these options sends none of them, and nothing is printed for it.
		if pr.RequiredApprovalsFromPeople != nil {
			parts = append(parts, fmt.Sprintf("%d from people", pr.GetRequiredApprovalsFromPeople()))
		}
		for _, who := range []struct {
			can  *bool
			text string
		}{
			{pr.AuthorCanApprove, "author can approve"},
			{pr.AgentsCanApprove, "agents can approve"},
			{pr.AppsCanApprove, "apps can approve"},
		} {
			if who.can != nil {
				parts = append(parts, fmt.Sprintf("%s: %s", who.text, map[bool]string{true: "yes", false: "no"}[*who.can]))
			}
		}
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
	if queue := rule.GetMergeQueue(); queue != nil {
		parts = append(parts, queueDetail(queue)...)
	}
	if len(parts) == 0 {
		return ""
	}
	return ": " + strings.Join(parts, ", ")
}

func minutes(n uint32) string {
	if n == 1 {
		return "1 minute"
	}
	return fmt.Sprintf("%d minutes", n)
}

// queueDetail prints the merge queue's settings. One the API left out has its default, as the API reads it.
func queueDetail(queue *code.MergeQueueRule) []string {
	value := map[string]uint32{}
	for _, limit := range queueLimits {
		value[limit.flag] = limit.unset
		if set := *limit.field(queue); set != nil {
			value[limit.flag] = *set
		}
	}
	method := "merge"
	for name, m := range queueMethods {
		if m == queue.MergeMethod {
			method = name
		}
	}
	parts := []string{"method " + method, "every entry must pass"}
	if queue.GroupingStrategy == code.MergeQueueRule_GROUPING_STRATEGY_HEADGREEN {
		parts[1] = "only the last entry of a group must pass"
	}
	tests, merges := "tests any number of entries at once", fmt.Sprintf("merges %d or more entries together", value["queue-min-entries-to-merge"])
	if most := value["queue-max-entries-to-build"]; most > 0 {
		tests = fmt.Sprintf("tests up to %d entries at once", most)
	}
	if most := value["queue-max-entries-to-merge"]; most > 0 {
		merges = fmt.Sprintf("merges %d to %d entries together", value["queue-min-entries-to-merge"], most)
	}
	return append(parts, tests, merges,
		fmt.Sprintf("waits %s before merging fewer", minutes(value["queue-min-entries-to-merge-wait-minutes"])),
		fmt.Sprintf("a required check may take %s", minutes(value["queue-check-response-timeout-minutes"])))
}
