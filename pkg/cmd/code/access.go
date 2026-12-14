package code

import (
	"fmt"

	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

var accessLevels = map[string]code.ActionsAccessLevel{
	"none":         code.ActionsAccessLevel_ACTIONS_ACCESS_LEVEL_NONE,
	"organization": code.ActionsAccessLevel_ACTIONS_ACCESS_LEVEL_ORGANIZATION,
}

func newAccess() *cobra.Command {
	o := &rulesetOptions{}
	cmd := &cobra.Command{
		Use:   "access [none|organization]",
		Short: "Show or change which Depot CI jobs may read a repository",
		Long: `Show or change the Access setting of a Depot Code repository: whether Depot CI jobs on other repositories in the
same organization may read it. With none, the default, only the repository's own jobs may read it. With organization,
jobs on any repository in the organization may read it. Access is never more than read access.

Without a level, prints the current one. The repository is inferred from local Git remotes; pass --repo to name a
Depot repository ID instead. Reading needs read access to the repository. Changing the setting needs organization
owner access.`,
		Example: `  # Show the current Access setting
  depot code repo access

  # Let Depot CI jobs on other repositories in the organization read this repository
  depot code repo access organization --repo <repository-id>`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var level code.ActionsAccessLevel
			if len(args) == 1 {
				var ok bool
				if level, ok = accessLevels[args[0]]; !ok {
					return fmt.Errorf("unknown access level %q: use none or organization", args[0])
				}
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			client := api.NewMergeRequestClient()
			var msg interface {
				proto.Message
				GetActionsAccessLevel() code.ActionsAccessLevel
			}
			if len(args) == 0 {
				res, err := client.GetRepositoryReviewSettings(cmd.Context(), rulesetRequest(o, &code.GetRepositoryReviewSettingsRequest{RepositoryId: o.repo}))
				if err != nil {
					return err
				}
				msg = res.Msg
			} else {
				res, err := client.UpdateRepositoryReviewSettings(cmd.Context(), rulesetRequest(o, &code.UpdateRepositoryReviewSettingsRequest{RepositoryId: o.repo, ActionsAccessLevel: &level}))
				if err != nil {
					return err
				}
				msg = res.Msg
			}
			for name, l := range accessLevels {
				if msg.GetActionsAccessLevel() == l {
					return o.write(cmd, msg, name+"\n")
				}
			}
			// The API leaves the level unset where it cannot store the setting yet.
			return fmt.Errorf("the Access setting is not available for this repository yet")
		},
	}
	o.flags(cmd)
	return cmd
}
