package registry

import (
	"fmt"
	"strings"

	"github.com/depot/cli/pkg/api"
	v1 "github.com/depot/cli/pkg/proto/depot/registry/v1beta1"
	"github.com/spf13/cobra"
)

func repositoryCommands(o *options) *cobra.Command {
	group := &cobra.Command{Use: "repository", Aliases: []string{"repositories"}, Short: "Manage repositories"}
	var p pagination
	list := command("list", "List repositories", 0, func(cmd *cobra.Command, args []string) error {
		if err := p.validate(); err != nil {
			return err
		}
		resp, err := call(cmd, o, &v1.ListRepositoriesRequest{Page: p.page, PageSize: p.size, Query: p.filter(cmd)}, api.NewSDKRegistryClient().ListRepositories)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	p.flags(list)
	var upstreamID, upstreamRepository, upstreamURL, upstreamName, username, authType, roleARN string
	var passwordStdin bool
	var keepCount, keepDays int32
	create := command("create <repository>", "Create a repository", 1, func(cmd *cobra.Command, args []string) error {
		if err := validateRepository(args[0], false); err != nil {
			return err
		}
		req := &v1.CreateRepositoryRequest{Repository: args[0]}
		hasUpstream := false
		for _, name := range []string{"upstream-id", "upstream-repository", "upstream-url", "upstream-name", "upstream-username", "upstream-auth-type", "upstream-role-arn", "upstream-password-stdin"} {
			hasUpstream = hasUpstream || cmd.Flags().Changed(name)
		}
		if hasUpstream {
			if upstreamID == "" && upstreamURL == "" {
				return fmt.Errorf("--upstream-id or --upstream-url is required with upstream settings")
			}
			if err := validateRepository(upstreamRepository, false); err != nil {
				return fmt.Errorf("--upstream-repository: %w", err)
			}
			req.Upstream = &v1.RepositoryUpstream{UpstreamRegistryId: upstreamID, UpstreamRepository: upstreamRepository}
			if upstreamID != "" {
				for _, name := range []string{"upstream-name", "upstream-username", "upstream-auth-type", "upstream-role-arn", "upstream-password-stdin"} {
					if cmd.Flags().Changed(name) {
						return fmt.Errorf("--%s requires --upstream-url", name)
					}
				}
			} else {
				if err := validateUpstreamURL(upstreamURL, "upstream-"); err != nil {
					return err
				}
				if !strings.Contains(upstreamURL, "://") {
					upstreamURL = "https://" + upstreamURL
				}
				name := upstreamName
				if !cmd.Flags().Changed("upstream-name") {
					name = args[0]
				}
				if strings.TrimSpace(name) == "" {
					return fmt.Errorf("--upstream-name must not be empty")
				}
				registry := &v1.CreateUpstreamRegistryRequest{Name: name, UpstreamUrl: upstreamURL, Username: username}
				switch authType {
				case "basic":
					registry.AuthType = v1.UpstreamRegistryAuthType_UPSTREAM_REGISTRY_AUTH_TYPE_BASIC
					if cmd.Flags().Changed("upstream-role-arn") {
						return fmt.Errorf("--upstream-role-arn requires --upstream-auth-type ecr")
					}
				case "ecr":
					registry.AuthType = v1.UpstreamRegistryAuthType_UPSTREAM_REGISTRY_AUTH_TYPE_ECR
					if strings.TrimSpace(roleARN) == "" {
						return fmt.Errorf("--upstream-role-arn is required for ECR")
					}
					if passwordStdin || cmd.Flags().Changed("upstream-username") {
						return fmt.Errorf("--upstream-username and --upstream-password-stdin cannot be used with --upstream-auth-type ecr")
					}
					registry.RoleArn = &roleARN
				default:
					return fmt.Errorf("--upstream-auth-type must be basic or ecr")
				}
				req.Upstream.Registry = registry
			}
		}
		if cmd.Flags().Changed("keep-count") {
			if keepCount < 1 {
				return fmt.Errorf("--keep-count must be positive")
			}
			req.Retention = &v1.RepositoryRetentionSettings{KeepCount: &keepCount}
		}
		if cmd.Flags().Changed("keep-days") {
			if keepDays < 1 {
				return fmt.Errorf("--keep-days must be positive")
			}
			req.Retention = &v1.RepositoryRetentionSettings{KeepDays: &keepDays}
		}
		if _, err := o.auth(); err != nil {
			return err
		}
		if passwordStdin {
			value, err := password(cmd)
			if err != nil {
				return err
			}
			req.Upstream.Registry.Password = value
		}
		resp, err := call(cmd, o, req, api.NewSDKRegistryClient().CreateRepository)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	create.Flags().StringVar(&upstreamID, "upstream-id", "", "Upstream registry ID for a pull-through repository")
	create.Flags().StringVar(&upstreamRepository, "upstream-repository", "", "Repository path at the upstream registry (required with --upstream-id or --upstream-url)")
	create.Long = "Create a repository with optional pull-through cache and retention settings in one operation."
	create.Example = `  # Create a repository with retention
  depot registry repository create team/app --keep-count 12

  # Create a pull-through repository with credentials from stdin
  depot registry repository create team/app --upstream-url registry.example.com --upstream-repository team/app --upstream-username <username> --upstream-password-stdin`
	create.Flags().StringVar(&upstreamURL, "upstream-url", "", "Registry URL or hostname for a new upstream")
	create.Flags().StringVar(&upstreamName, "upstream-name", "", "New upstream display name (defaults to repository)")
	create.Flags().StringVar(&username, "upstream-username", "", "Basic-auth username for a new upstream")
	create.Flags().StringVar(&authType, "upstream-auth-type", "basic", "Upstream authentication type (basic, ecr)")
	create.Flags().StringVar(&roleARN, "upstream-role-arn", "", "AWS role ARN (required when --upstream-auth-type is ecr)")
	create.Flags().BoolVar(&passwordStdin, "upstream-password-stdin", false, "Read the upstream password from stdin")
	create.Flags().Int32Var(&keepCount, "keep-count", 0, "Number of tagged images to keep")
	create.Flags().Int32Var(&keepDays, "keep-days", 0, "Maximum tagged-image age in days")
	create.MarkFlagsMutuallyExclusive("keep-count", "keep-days")
	create.MarkFlagsMutuallyExclusive("upstream-id", "upstream-url")
	remove := destructive(command("delete <repository>", "Delete a repository and its images", 1, func(cmd *cobra.Command, args []string) error {
		if err := validateRepository(args[0], false); err != nil {
			return err
		}
		if err := confirm(cmd); err != nil {
			return err
		}
		resp, err := call(cmd, o, &v1.DeleteRepositoryRequest{Repository: args[0]}, api.NewSDKRegistryClient().DeleteRepository)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	}))
	group.AddCommand(list, create, remove)
	return group
}

func imageCommands(o *options) *cobra.Command {
	group := &cobra.Command{Use: "image", Aliases: []string{"images"}, Short: "Inspect and delete repository images"}
	var p pagination
	var status string
	list := command("list <repository>", "List images in one repository", 1, func(cmd *cobra.Command, args []string) error {
		if err := validateRepository(args[0], false); err != nil {
			return err
		}
		if err := p.validate(); err != nil {
			return err
		}
		statuses := map[string]v1.ImageTagStatus{"all": v1.ImageTagStatus_IMAGE_TAG_STATUS_UNSPECIFIED, "tagged": v1.ImageTagStatus_IMAGE_TAG_STATUS_TAGGED, "untagged": v1.ImageTagStatus_IMAGE_TAG_STATUS_UNTAGGED}
		value, ok := statuses[status]
		if !ok {
			return fmt.Errorf("--tag-status must be all, tagged, or untagged")
		}
		resp, err := call(cmd, o, &v1.ListImagesRequest{Repository: args[0], Page: p.page, PageSize: p.size, TagQuery: p.filter(cmd), TagStatus: value}, api.NewSDKRegistryClient().ListImages)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	p.flags(list)
	list.Flags().Lookup("query").Usage = "Filter image tags"
	list.Flags().StringVar(&status, "tag-status", "all", "Filter: all, tagged, or untagged")
	inspect := command("inspect <repository> <tag-or-digest>", "Inspect an image (manifest is base64 in JSON)", 2, func(cmd *cobra.Command, args []string) error {
		if err := validateRepository(args[0], false); err != nil {
			return err
		}
		resp, err := call(cmd, o, &v1.GetImageDetailRequest{Repository: args[0], Reference: args[1]}, api.NewSDKRegistryClient().GetImageDetail)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})
	var digests, tags []string
	remove := destructive(command("delete <repository>", "Delete images by digest or tag", 1, func(cmd *cobra.Command, args []string) error {
		if err := validateRepository(args[0], false); err != nil {
			return err
		}
		if err := confirm(cmd); err != nil {
			return err
		}
		if len(digests)+len(tags) == 0 {
			return fmt.Errorf("at least one --digest or --tag is required")
		}
		req := &v1.BatchDeleteImageRequest{Repository: args[0]}
		for _, value := range digests {
			if !digestPattern.MatchString(value) {
				return fmt.Errorf("--digest must be a sha256 digest")
			}
			value := value
			req.ImageIds = append(req.ImageIds, &v1.ImageIdentifier{ImageDigest: &value})
		}
		for _, value := range tags {
			if !tagPattern.MatchString(value) {
				return fmt.Errorf("invalid --tag")
			}
			value := value
			req.ImageIds = append(req.ImageIds, &v1.ImageIdentifier{ImageTag: &value})
		}
		resp, err := call(cmd, o, req, api.NewSDKRegistryClient().BatchDeleteImage)
		if err != nil {
			return err
		}
		if err := write(cmd, resp); err != nil {
			return err
		}
		if len(resp.Failures) > 0 {
			return fmt.Errorf("%d image deletion(s) failed; see failures in JSON output", len(resp.Failures))
		}
		return nil
	}))
	remove.Flags().StringArrayVar(&digests, "digest", nil, "Image digest to delete (repeatable; removes all associated tags)")
	remove.Flags().StringArrayVar(&tags, "tag", nil, "Image tag to delete (repeatable)")
	group.AddCommand(list, inspect, remove)
	return group
}

func tagCommands(o *options) *cobra.Command {
	group := &cobra.Command{Use: "tag", Short: "Manage image tags"}
	group.AddCommand(destructive(command("delete <repository> <tag>", "Remove a tag from an image", 2, func(cmd *cobra.Command, args []string) error {
		if err := validateRepository(args[0], false); err != nil {
			return err
		}
		if !tagPattern.MatchString(args[1]) {
			return fmt.Errorf("invalid tag")
		}
		if err := confirm(cmd); err != nil {
			return err
		}
		resp, err := call(cmd, o, &v1.DeleteTagRequest{Repository: args[0], Tag: args[1]}, api.NewSDKRegistryClient().DeleteTag)
		if err != nil {
			return err
		}
		return write(cmd, resp)
	})))
	return group
}
