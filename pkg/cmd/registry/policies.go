package registry

import (
	"fmt"
	"regexp"
	"time"

	"github.com/depot/cli/pkg/api"
	v1 "github.com/depot/cli/pkg/proto/depot/registry/v1beta1"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var tagPattern = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)
var digestPattern = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)

func tokenCommands(o *options) *cobra.Command {
	group := &cobra.Command{Use: "token", Aliases: []string{"tokens"}, Short: "Manage registry pull/push tokens"}
	var p pagination
	list := command("list", "List token metadata (never secrets)", 0, func(cmd *cobra.Command, args []string) error {
		if err := p.validate(); err != nil {
			return err
		}
		resp, err := call(cmd, o, &v1.ListTokensRequest{Page: p.page, PageSize: p.size, Query: p.filter(cmd)}, api.NewSDKRegistryClient().ListTokens)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	p.flags(list)
	var permission, expires, description string
	var scopes []string
	create := command("create <name>", "Create a token and print its one-time secret", 1, func(cmd *cobra.Command, args []string) error {
		if len(args[0]) > 100 || len(description) > 1000 {
			return fmt.Errorf("name must be at most 100 characters and description at most 1000")
		}
		req := &v1.CreateTokenRequest{Name: args[0], RepositoryScopes: scopes}
		switch permission {
		case "pull":
			req.Permission = v1.RegistryAccessTokenPermission_REGISTRY_ACCESS_TOKEN_PERMISSION_PULL
		case "push":
			req.Permission = v1.RegistryAccessTokenPermission_REGISTRY_ACCESS_TOKEN_PERMISSION_PUSH
		default:
			return fmt.Errorf("--permission must be pull or push")
		}
		if len(scopes) == 0 || len(scopes) > 50 {
			return fmt.Errorf("provide 1-50 --scope values; use '**' explicitly for all repositories")
		}
		for _, scope := range scopes {
			if err := validateRepository(scope, true); err != nil {
				return err
			}
		}
		if cmd.Flags().Changed("description") {
			req.Description = &description
		}
		if cmd.Flags().Changed("expires-at") {
			expiry, err := time.Parse(time.RFC3339, expires)
			if err != nil || !expiry.After(time.Now()) {
				return fmt.Errorf("--expires-at must be a future RFC3339 timestamp")
			}
			req.ExpiresAt = timestamppb.New(expiry)
		}
		resp, err := call(cmd, o, req, api.NewSDKRegistryClient().CreateToken)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	create.Flags().StringVar(&permission, "permission", "", "Token permission: pull or push (required)")
	create.Flags().StringArrayVar(&scopes, "scope", nil, "Repository scope, such as team/* (required, repeatable)")
	create.Flags().StringVar(&expires, "expires-at", "", "Expiry as an RFC3339 timestamp; omitted means no expiry")
	create.Flags().StringVar(&description, "description", "", "Token description")
	create.Long = "Create a registry token. The secret appears once in stdout; store it securely.\nOrganization-token creation must be enabled for your organization."
	revoke := destructive(command("revoke <token-id>", "Revoke a registry access token", 1, func(cmd *cobra.Command, args []string) error {
		if err := confirm(cmd); err != nil {
			return err
		}
		resp, err := call(cmd, o, &v1.RevokeTokenRequest{TokenId: args[0]}, api.NewSDKRegistryClient().RevokeToken)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	}))
	group.AddCommand(list, create, revoke)
	return group
}

func retentionCommands(o *options) *cobra.Command {
	group := &cobra.Command{Use: "retention", Short: "Manage explicit retention policies", Long: "Manage explicit retention policies by repository path or pattern. Quote '*' and '**'.\nDeleting a policy removes its override; inherited retention can still apply."}
	get := command("get <repository-or-pattern>", "Get the explicit retention policy", 1, func(cmd *cobra.Command, args []string) error {
		if err := validateRepository(args[0], true); err != nil {
			return err
		}
		resp, err := call(cmd, o, &v1.GetRetentionPolicyRequest{Repository: args[0]}, api.NewSDKRegistryClient().GetRetentionPolicy)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	var count, days int32
	set := destructive(command("set <repository-or-pattern>", "Set retention (can delete older images)", 1, func(cmd *cobra.Command, args []string) error {
		if err := validateRepository(args[0], true); err != nil {
			return err
		}
		if err := confirm(cmd); err != nil {
			return err
		}
		hasCount, hasDays := cmd.Flags().Changed("keep-count"), cmd.Flags().Changed("keep-days")
		if hasCount == hasDays || (hasCount && count <= 0) || (hasDays && days <= 0) {
			return fmt.Errorf("set exactly one positive --keep-count or --keep-days")
		}
		req := &v1.UpsertRetentionPolicyRequest{Repository: args[0], Enabled: true}
		if hasCount {
			req.KeepCount = &count
		} else {
			req.KeepDays = &days
		}
		resp, err := call(cmd, o, req, api.NewSDKRegistryClient().UpsertRetentionPolicy)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	}))
	set.Flags().Int32Var(&count, "keep-count", 0, "Number of images to keep")
	set.Flags().Int32Var(&days, "keep-days", 0, "Number of days to keep images")
	remove := destructive(command("delete <repository-or-pattern>", "Remove an explicit retention policy", 1, func(cmd *cobra.Command, args []string) error {
		if err := validateRepository(args[0], true); err != nil {
			return err
		}
		if err := confirm(cmd); err != nil {
			return err
		}
		resp, err := call(cmd, o, &v1.DeleteRetentionPolicyRequest{Repository: args[0]}, api.NewSDKRegistryClient().DeleteRetentionPolicy)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	}))
	group.AddCommand(get, set, remove)
	return group
}
