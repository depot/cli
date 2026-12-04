package mr

import (
	"connectrpc.com/connect"
	"fmt"
	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
	"strings"
)

// viewerLabels names who a token acts as. A kind this CLI does not know is refused, not guessed.
var viewerLabels = map[code.MergeRequestActor_Kind]string{
	code.MergeRequestActor_KIND_USER:               "User",
	code.MergeRequestActor_KIND_AGENT:              "Agent",
	code.MergeRequestActor_KIND_SYSTEM:             "System",
	code.MergeRequestActor_KIND_CI_JOB:             "CI job",
	code.MergeRequestActor_KIND_ORGANIZATION_TOKEN: "Organization token",
	code.MergeRequestActor_KIND_APP:                "App",
}

func newViewer(o *options) *cobra.Command {
	return &cobra.Command{
		Use: "viewer", Short: "Show who the token acts as and in which organization",
		Long: "Show who the token acts as on merge requests: a user, a Depot CI job, an organization token or an app, and the organization it acts in.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := o.authenticateUser(cmd); err != nil {
				return err
			}
			response, err := api.NewMergeRequestClient().GetViewer(cmd.Context(), request(o, &code.GetViewerRequest{}))
			if err != nil {
				if connect.CodeOf(err) == connect.CodeUnimplemented || (connect.CodeOf(err) == connect.CodeUnknown && strings.Contains(err.Error(), "Route POST:/depot.code.v1beta2.MergeRequestService/GetViewer not found")) {
					return fmt.Errorf("this Depot server does not support viewer identity yet")
				}
				return err
			}
			result := response.Msg
			label := viewerLabels[result.Viewer.GetKind()]
			if result.OrgId == "" || result.Viewer.GetId() == "" || label == "" {
				return fmt.Errorf("API returned no authenticated identity")
			}
			if o.org != "" && result.OrgId != o.org {
				return fmt.Errorf("API returned a viewer from another organization")
			}
			if o.json {
				return o.writeJSON(cmd, result)
			}
			viewer := printable(result.Viewer.Id)
			if name := printable(result.Viewer.DisplayName); name != "" {
				viewer += " (" + name + ")"
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\nOrganization: %s\n", label, viewer, printable(result.OrgId))
			return err
		},
	}
}
