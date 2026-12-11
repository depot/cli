package code

import (
	"fmt"
	"io"
	"strings"

	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

// checkFlag is the flag of create and edit that requires a check of each source.
var checkFlag = map[code.RequiredStatusChecksRule_StatusCheck_Source]string{
	code.RequiredStatusChecksRule_StatusCheck_SOURCE_WORKFLOW:    "--require-check",
	code.RequiredStatusChecksRule_StatusCheck_SOURCE_JOB:         "--require-job",
	code.RequiredStatusChecksRule_StatusCheck_SOURCE_AGENT_CHECK: "--require-agent-check",
	code.RequiredStatusChecksRule_StatusCheck_SOURCE_REPORTED:    "--require-reported-check",
}

func newRulesetChecks() *cobra.Command {
	o := &rulesetOptions{}
	cmd := &cobra.Command{Use: "checks", Aliases: []string{"check-names"}, Short: "List the checks a repository ran lately, to require by name", Args: cobra.NoArgs,
		Long: `List the checks a repository ran in the last four weeks: the names a ruleset can require, as the web editor
offers them. Nothing is saved.

Each line is the flag of ` + "`depot code ruleset create`" + ` and ` + "`edit`" + ` that requires the check, then its name as the flag takes
it: --require-check for a Depot CI workflow, --require-job for one of its jobs, --require-agent-check for an agent
check and --require-reported-check for a check an installed app or an organization token reported. A line that
starts with unknown-kind is a check this version of the CLI cannot require. Quote a name that holds a space.
A check missing here has not run lately, and requiring it blocks every merge until it runs. When the repository
ran more checks than were read, the last line, on standard error, says the list is partial: then a missing check
may still have run. A control or invisible character in a name is printed as a space, and a line on standard error
says so: take that name from --output json, which prints it exactly.

--output json prints one object that always has both fields:
  checks      array of {"context": name, "source": kind}, in the order of the text output. source is one of
              SOURCE_WORKFLOW, SOURCE_JOB, SOURCE_AGENT_CHECK, SOURCE_REPORTED; read any other as a kind this
              version of the CLI does not know.
  incomplete  true when the repository ran more checks than were read, so checks may miss some.`,
		Example: `  # Which checks can a ruleset of this repository require?
  depot code ruleset checks

  # The workflow names only, one per line
  depot code ruleset checks --output json | jq -r '.checks[] | select(.source == "SOURCE_WORKFLOW") | .context'`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			res, err := api.NewRulesetClient().ListRepositoryCheckNames(cmd.Context(), rulesetRequest(o, &code.ListRepositoryCheckNamesRequest{RepositoryId: o.repo}))
			if err != nil {
				if api.Unserved(err) {
					return fmt.Errorf("this API cannot list the checks a repository ran, or rulesets are not enabled for this organization; nothing was listed: %w", err)
				}
				return err
			}
			// A check sent without a source is a workflow, and is printed as one in both formats.
			for _, check := range res.Msg.Checks {
				check.Source = checkSource(check)
			}
			if o.output == "json" {
				// Every field is printed, so an empty list is "checks": [] and a script can read both fields unguarded.
				data, err := (protojson.MarshalOptions{Indent: "  ", EmitUnpopulated: true}).Marshal(res.Msg)
				if err != nil {
					return err
				}
				_, err = io.WriteString(cmd.OutOrStdout(), string(data)+"\n")
				return err
			}
			var b strings.Builder
			altered := false
			for _, check := range res.Msg.Checks {
				flag, known := checkFlag[check.Source]
				if !known {
					flag = "unknown-kind"
				}
				altered = altered || clean(check.Context) != check.Context
				fmt.Fprintf(&b, "%s\t%s\n", flag, clean(check.Context))
			}
			if _, err := io.WriteString(cmd.OutOrStdout(), b.String()); err != nil {
				return err
			}
			if len(res.Msg.Checks) == 0 && !res.Msg.Incomplete {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "No checks ran in the last four weeks")
			}
			if altered {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "A name above holds a character that cannot be shown and is printed as a space; take the exact name from --output json.")
			}
			if res.Msg.Incomplete {
				_, _ = fmt.Fprintln(cmd.ErrOrStderr(), "This list is partial: the repository ran more checks in the last four weeks than the API reads at once, so a check missing here may still have run.")
			}
			return nil
		},
	}
	o.flags(cmd)
	return cmd
}
