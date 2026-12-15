package ci

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/config"
	"github.com/depot/cli/pkg/helpers"
	civ1 "github.com/depot/cli/pkg/proto/depot/ci/v1"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
)

// NewCmdJob shows one CI job: what it asked to run on, and for each attempt the machine it ran on and how it ended.
func NewCmdJob() *cobra.Command {
	var orgID, token, output, jobID string
	cmd := &cobra.Command{
		Use:   "job [job-id]",
		Short: "Show a CI job, the runner each attempt ran on, and how each attempt ended",
		Long:  "Show one CI job: its runs-on labels and, for each attempt, the CPUs, memory and disk of the machine it ran on and why it ended. A value CI did not report is shown as \"-\", never as zero. The job ID is `job_id` in `depot ci status <run-id> --output json`.",
		Args:  cobra.MaximumNArgs(1),
		Example: `  # Show a job and the runner each of its attempts ran on
  depot ci job <job-id>

  # The same as JSON
  depot ci job --job <job-id> --output json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateTextOrJSONOutput(output); err != nil {
				return err
			}
			if len(args) == 1 {
				if cmd.Flags().Changed("job") {
					return fmt.Errorf("positional job ID cannot be combined with --job")
				}
				jobID = args[0]
			}
			if strings.TrimSpace(jobID) == "" {
				return fmt.Errorf("job ID is required")
			}
			if orgID == "" {
				orgID = config.GetCurrentOrganization()
			}
			tokenVal, err := helpers.ResolveTurnReadAuth(cmd.Context(), token)
			if err != nil {
				return err
			}
			if tokenVal == "" {
				return fmt.Errorf("missing API token, please run `depot login`")
			}
			resp, err := api.CIGetJob(cmd.Context(), tokenVal, orgID, jobID)
			if err != nil {
				return fmt.Errorf("failed to get CI job: %w", err)
			}
			if outputIsJSON(output) {
				// Unset fields are left out, so a runner CI did not report is absent and not a row of zeros.
				data, err := (protojson.MarshalOptions{UseProtoNames: true, Indent: "  "}).Marshal(resp)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
				return err
			}
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "Job:      %s (%s)\n", stepDisplayText(resp.JobDisplayName), stepDisplayText(resp.JobId))
			fmt.Fprintf(out, "Workflow: %s\n", stepDisplayText(resp.WorkflowPath))
			fmt.Fprintf(out, "Status:   %s\n", stepDisplayText(strings.TrimSpace(resp.JobStatus+" "+resp.JobConclusion)))
			fmt.Fprintf(out, "Runs on:  %s\n", stepDisplayText(jobRunsOnText(resp.RunsOn)))
			if resp.JobErrorMessage != "" {
				fmt.Fprintf(out, "Error:    %s\n", stepDisplayText(resp.JobErrorMessage))
			}
			if len(resp.Attempts) == 0 {
				_, err = fmt.Fprintln(out, "No attempts yet.")
				return err
			}
			fmt.Fprintln(out)
			w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
			fmt.Fprintln(w, "ATTEMPT\tID\tSTATUS\tRESULT\tENDED\tCPUS\tMEMORY\tDISK\tARCH\tERROR")
			for _, attempt := range resp.Attempts {
				cpus, memory, disk, arch := "-", "-", "-", "-"
				if runner := attempt.Runner; runner != nil {
					cpus, arch = positiveText(runner.Cpus, ""), stepDisplayText(runner.Architecture)
					memory, disk = positiveText(runner.MemoryMb, " MiB"), positiveText(runner.DiskGb, " GiB")
				}
				fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", attempt.Attempt, stepDisplayText(attempt.AttemptId), stepDisplayText(attempt.Status), stepDisplayText(attempt.Conclusion), stepDisplayText(attempt.EndReason), cpus, memory, disk, arch, stepDisplayText(attempt.ErrorMessage))
			}
			return w.Flush()
		},
	}
	cmd.Flags().StringVar(&jobID, "job", "", "Job ID (alternative to the positional argument)")
	cmd.Flags().StringVar(&orgID, "org", "", "Organization ID (required when user is a member of multiple organizations)")
	cmd.Flags().StringVar(&token, "token", "", "Depot API token")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format (json)")
	return cmd
}

// jobRunsOnText is the job's runs-on as written: its labels, or its image and size.
func jobRunsOnText(runsOn *civ1.JobDetailRunsOn) string {
	if runsOn == nil {
		return ""
	}
	parts := append([]string{}, runsOn.Labels...)
	if runsOn.Image != "" {
		parts = append(parts, "image "+runsOn.Image)
	}
	if runsOn.Size != "" {
		parts = append(parts, "size "+runsOn.Size)
	}
	if runsOn.Cpus > 0 {
		parts = append(parts, fmt.Sprintf("%d CPUs", runsOn.Cpus))
	}
	if runsOn.MemoryGb > 0 {
		parts = append(parts, fmt.Sprintf("%d GB", runsOn.MemoryGb))
	}
	return strings.Join(parts, ", ")
}

// positiveText shows a reported amount; zero is how the API says it does not know.
func positiveText(value int32, unit string) string {
	if value <= 0 {
		return "-"
	}
	return fmt.Sprintf("%d%s", value, unit)
}
