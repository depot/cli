package registry

import (
	"fmt"
	"strings"

	"github.com/depot/cli/pkg/api"
	v1 "github.com/depot/cli/pkg/proto/depot/registry/v1beta1"
	"github.com/spf13/cobra"
)

func upstreamCommands(o *options) *cobra.Command {
	group := &cobra.Command{Use: "upstream", Aliases: []string{"upstreams"}, Short: "Manage shared upstream registries", Long: "Manage registry connections and credentials shared by repositories in your organization. Use repository create --upstream-id to select one for a new repository."}
	list := command("list", "List shared upstream registries", 0, func(cmd *cobra.Command, args []string) error {
		resp, err := call(cmd, o, &v1.ListUpstreamRegistriesRequest{}, api.NewSDKRegistryClient().ListUpstreamRegistries)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	var url, username, authType, role string
	var fromStdin bool
	create := command("create <name>", "Create a shared upstream registry", 1, func(cmd *cobra.Command, args []string) error {
		if err := validateUpstreamURL(url, ""); err != nil {
			return err
		}
		if !strings.Contains(url, "://") {
			url = "https://" + url
		}
		req := &v1.CreateUpstreamRegistryRequest{Name: args[0], UpstreamUrl: url, Username: username}
		switch authType {
		case "basic":
			req.AuthType = v1.UpstreamRegistryAuthType_UPSTREAM_REGISTRY_AUTH_TYPE_BASIC
			if cmd.Flags().Changed("role-arn") {
				return fmt.Errorf("--role-arn requires --auth-type ecr")
			}
		case "ecr":
			req.AuthType = v1.UpstreamRegistryAuthType_UPSTREAM_REGISTRY_AUTH_TYPE_ECR
			if strings.TrimSpace(role) == "" {
				return fmt.Errorf("--role-arn is required when --auth-type is ecr")
			}
			if fromStdin || cmd.Flags().Changed("username") {
				return fmt.Errorf("--username and --password-stdin cannot be used with --auth-type ecr")
			}
			req.RoleArn = &role
		default:
			return fmt.Errorf("--auth-type must be basic or ecr")
		}
		if _, err := o.auth(); err != nil {
			return err
		}
		if fromStdin {
			var err error
			req.Password, err = password(cmd)
			if err != nil {
				return err
			}
		}
		resp, err := call(cmd, o, req, api.NewSDKRegistryClient().CreateUpstreamRegistry)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	create.Flags().StringVar(&url, "url", "", "Upstream registry URL (required)")
	create.Flags().StringVar(&username, "username", "", "Basic-auth username")
	create.Flags().StringVar(&authType, "auth-type", "basic", "Authentication type (basic, ecr)")
	create.Flags().StringVar(&role, "role-arn", "", "AWS role ARN (required when --auth-type is ecr)")
	create.Flags().BoolVar(&fromStdin, "password-stdin", false, "Read the password from stdin")
	_ = create.MarkFlagRequired("url")
	list.Long = "List shared registry connections and their IDs. Passwords are never returned."
	create.Long = "Create a registry connection that can be reused by multiple repositories. Credentials are read from stdin when --password-stdin is set. The JSON response includes the upstream registry ID for repository create --upstream-id."
	create.Example = `  # Configure Docker Hub with a password or access token supplied on stdin
  depot registry upstream create dockerhub --url https://registry-1.docker.io --username <username> --password-stdin

  # Configure a shared anonymous registry connection
  depot registry upstream create ghcr --url https://ghcr.io`
	var updateURL, updateUsername, updateRole string
	var updatePassword bool
	update := command("update <upstream-id>", "Update a shared upstream registry", 1, func(cmd *cobra.Command, args []string) error {
		req := &v1.UpdateUpstreamRegistryRequest{UpstreamRegistryId: args[0]}
		if cmd.Flags().Changed("url") {
			if err := validateUpstreamURL(updateURL, ""); err != nil {
				return err
			}
			if !strings.Contains(updateURL, "://") {
				updateURL = "https://" + updateURL
			}
			req.UpstreamUrl = &updateURL
		}
		if cmd.Flags().Changed("username") {
			req.Username = &updateUsername
		}
		if cmd.Flags().Changed("role-arn") {
			req.RoleArn = &updateRole
		}
		if req.UpstreamUrl == nil && req.Username == nil && req.RoleArn == nil && !updatePassword {
			return fmt.Errorf("specify --url, --username, --role-arn, or --password-stdin to update")
		}
		if _, err := o.auth(); err != nil {
			return err
		}
		if updatePassword {
			value, err := password(cmd)
			if err != nil {
				return err
			}
			req.Password = &value
		}
		resp, err := call(cmd, o, req, api.NewSDKRegistryClient().UpdateUpstreamRegistry)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	update.Flags().StringVar(&updateURL, "url", "", "New upstream URL")
	update.Flags().StringVar(&updateUsername, "username", "", "New username (empty clears it)")
	update.Flags().StringVar(&updateRole, "role-arn", "", "New AWS role ARN")
	update.Flags().BoolVar(&updatePassword, "password-stdin", false, "Read a new password from stdin (empty clears it)")
	remove := destructive(command("delete <upstream-id>", "Delete a shared upstream registry", 1, func(cmd *cobra.Command, args []string) error {
		if err := confirm(cmd); err != nil {
			return err
		}
		resp, err := call(cmd, o, &v1.DeleteUpstreamRegistryRequest{UpstreamRegistryId: args[0]}, api.NewSDKRegistryClient().DeleteUpstreamRegistry)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	}))
	update.Long = "Update only the supplied fields of a shared upstream registry. Changes apply to every repository that uses it. Omitted credentials are preserved; an explicitly empty username or password clears that field."
	remove.Long = "Delete a shared upstream registry and its repository mappings. The repositories remain, but no longer pull through this connection. Requires --yes."
	group.AddCommand(list, create, update, remove)
	return group
}
