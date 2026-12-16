package ci

import (
	"encoding/json"
	"errors"
	"fmt"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/config"
	"github.com/depot/cli/pkg/helpers"
	civ1 "github.com/depot/cli/pkg/proto/depot/ci/v1"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/structpb"
)

func NewCmdRepositoryDispatch() *cobra.Command {
	var (
		orgID         string
		token         string
		repo          string
		eventType     string
		clientPayload string
		output        string
	)

	cmd := &cobra.Command{
		Use:   "repository-dispatch",
		Short: "Send a repository_dispatch event to a Depot Code repository",
		Long: `Send a repository_dispatch event to a Depot Code repository. Every workflow on the repository's
default branch whose on.repository_dispatch trigger accepts the event type starts in one run.

Workflows receive --event-type as github.event.action and --client-payload as
github.event.client_payload. For a GitHub repository, send repository_dispatch to GitHub instead.`,
		Example: `  # Send an event with no payload
  depot ci repository-dispatch --repo my-org/my-repo --event-type deploy

  # Send an event with a JSON payload
  depot ci repository-dispatch --repo my-org/my-repo --event-type deploy \
    --client-payload '{"environment":"staging","version":"1.2.3"}'

  # Output the RPC response as JSON
  depot ci repository-dispatch --repo my-org/my-repo --event-type deploy --output json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			payload, err := parseClientPayload(clientPayload)
			if err != nil {
				return err
			}

			if orgID == "" {
				orgID = config.GetCurrentOrganization()
			}

			tokenVal, err := helpers.ResolveOrgAuth(ctx, token)
			if err != nil {
				return err
			}
			if tokenVal == "" {
				return fmt.Errorf("missing API token, please run `depot login`")
			}

			resp, err := api.CIDispatchRepositoryEvent(ctx, tokenVal, orgID, &civ1.DispatchRepositoryEventRequest{
				Repo:          repo,
				EventType:     eventType,
				ClientPayload: payload,
			})
			if err != nil {
				// The API answers a bare "Not found" when Depot Code dispatch is off for the organization;
				// every other NotFound (unknown repository, no matching workflow) says why in words.
				var connectErr *connect.Error
				if errors.As(err, &connectErr) && connectErr.Code() == connect.CodeNotFound && connectErr.Message() == "Not found" {
					return fmt.Errorf("failed to send repository_dispatch: repository_dispatch to Depot Code repositories is not enabled for this organization")
				}
				return fmt.Errorf("failed to send repository_dispatch: %w", err)
			}

			if output == "json" {
				return writeJSON(resp)
			}

			fmt.Printf("Sent repository_dispatch %q; run %s queued\n", eventType, resp.RunId)
			fmt.Printf("View in Depot: https://depot.dev/orgs/%s/workflows/%s\n", resp.OrgId, resp.RunId)
			return nil
		},
	}

	cmd.Flags().StringVar(&orgID, "org", "", "Organization ID (required when user is a member of multiple organizations)")
	cmd.Flags().StringVar(&token, "token", "", "Depot API token")
	cmd.Flags().StringVar(&repo, "repo", "", "Target Depot Code repository, by name or ID (required)")
	cmd.Flags().StringVar(&eventType, "event-type", "", "Event type, matched against on.repository_dispatch.types (required)")
	cmd.Flags().StringVar(&clientPayload, "client-payload", "", "JSON object workflows receive as github.event.client_payload")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format (json)")

	_ = cmd.MarkFlagRequired("repo")
	_ = cmd.MarkFlagRequired("event-type")

	return cmd
}

// parseClientPayload parses --client-payload, which must be a JSON object when set.
func parseClientPayload(raw string) (*structpb.Struct, error) {
	if raw == "" {
		return nil, nil
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return nil, fmt.Errorf("invalid --client-payload: not valid JSON: %w", err)
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid --client-payload: must be a JSON object, like '{\"key\":\"value\"}'")
	}
	return structpb.NewStruct(object)
}
