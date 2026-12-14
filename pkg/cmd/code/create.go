package code

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	gitv1 "github.com/depot/cli/pkg/proto/depot/git/v1"
	"github.com/spf13/cobra"
)

func newCreate() *cobra.Command {
	o := &readOptions{turnOK: true}
	var branch, github string
	cmd := &cobra.Command{
		Use: "create [name]", Short: "Create a Depot Code repository, empty or as a mirror of a GitHub repository",
		Long: `Create an empty Git repository hosted by Depot. Names can include slash-separated
namespaces, such as team/service. Uses the current organization unless --org is set.
Requires an organization owner credential; in an agent session it acts as the person the turn works for.
Prints the repository ID and HTTPS clone URL.

With --github owner/repository, create a mirror of that GitHub repository instead and start its first pull.
The organization needs a GitHub Code Access connection that can read the repository. The mirror takes the
GitHub name unless a name is given. --default-branch is required and must be the GitHub repository's default branch.
The mirror refuses Git requests until the first pull has finished.

Creation does not initialize a local checkout, configure Git credentials, or push commits.
If a request times out, check whether the repository was created before retrying.`,
		Example: `  # Create a repository in the current organization
  depot code repo create my-service

  # Choose an organization and default branch, with scriptable output
  depot code repo create team/service --org <org-id> --default-branch develop --output json

  # Mirror a GitHub repository
  depot code repo create --github my-org/my-service --default-branch main`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var upstream *gitv1.UpstreamConfig
			if cmd.Flags().Changed("github") {
				// Accept the clone form; a GitHub repository name never ends in .git.
				github = strings.TrimSuffix(github, ".git")
				owner, repository, ok := strings.Cut(github, "/")
				if !ok || owner == "" || repository == "" || strings.ContainsAny(github, " \t") || strings.Contains(repository, "/") {
					return fmt.Errorf("--github must be owner/repository")
				}
				// The API stores the branch as given, and a wrong one leaves the mirror pointing at a ref that does not exist.
				if !cmd.Flags().Changed("default-branch") {
					return fmt.Errorf("--github needs --default-branch set to the GitHub repository's default branch")
				}
				upstream = &gitv1.UpstreamConfig{Provider: gitv1.UpstreamProvider_UPSTREAM_PROVIDER_GITHUB, Owner: owner, Name: repository, DefaultBranch: branch}
				if len(args) == 0 {
					args = []string{github}
				}
			}
			if len(args) == 0 || strings.TrimSpace(args[0]) == "" {
				return fmt.Errorf("repository name must not be blank")
			}
			if strings.TrimSpace(branch) == "" {
				return fmt.Errorf("--default-branch must not be blank")
			}
			if o.output != "" && o.output != "json" {
				return fmt.Errorf("unsupported output format %q: use json", o.output)
			}
			if err := o.authenticate(cmd); err != nil {
				return err
			}
			if err := o.turnOrg(); err != nil {
				return err
			}
			org := o.org
			client := api.NewGitRepositoryClient()
			response, err := client.Create(cmd.Context(), api.WithAuthenticationAndOrg(connect.NewRequest(&gitv1.CreateRequest{
				CanonicalName: args[0], DefaultBranch: branch, ObjectFormat: gitv1.ObjectFormat_OBJECT_FORMAT_SHA1, Upstream: upstream,
			}), o.token, org))
			if err != nil {
				return err
			}
			if response.Msg.GetId() == "" {
				return fmt.Errorf("create repository returned no repository ID; check whether it was created before retrying")
			}
			cloneURL := (&url.URL{Scheme: "https", Host: org + ".code.depot.dev", Path: "/" + args[0]}).String()
			if upstream != nil {
				// Nothing else starts the first pull, and until it finishes the mirror refuses Git requests.
				var pullErr error
				for attempt := 0; attempt < 3; attempt++ {
					_, pullErr = client.PullUpstream(cmd.Context(), api.WithAuthenticationAndOrg(connect.NewRequest(&gitv1.PullUpstreamRequest{Id: response.Msg.Id}), o.token, org))
					if pullErr == nil {
						break
					}
				}
				if pullErr != nil {
					return fmt.Errorf("created mirror %s (%s) but could not start its first pull; delete the mirror in Depot Code and create it again: %w", args[0], response.Msg.Id, pullErr)
				}
				if o.output == "json" {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
						RepositoryID  string `json:"repositoryId"`
						Name          string `json:"name"`
						DefaultBranch string `json:"defaultBranch"`
						CloneURL      string `json:"cloneUrl"`
						GitHub        string `json:"github"`
					}{response.Msg.Id, args[0], branch, cloneURL, github})
				}
				_, err = fmt.Fprintf(cmd.OutOrStdout(), "Created %s (%s), a mirror of github.com/%s\nClone URL: %s\nThe first pull has started. The mirror refuses Git requests until it finishes.\n", args[0], response.Msg.Id, github, cloneURL)
				return err
			}
			if o.output == "json" {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
					RepositoryID  string `json:"repositoryId"`
					Name          string `json:"name"`
					DefaultBranch string `json:"defaultBranch"`
					CloneURL      string `json:"cloneUrl"`
				}{response.Msg.Id, args[0], branch, cloneURL})
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Created %s (%s)\nClone URL: %s\n", args[0], response.Msg.Id, cloneURL)
			return err
		},
	}
	o.flags(cmd)
	cmd.Flags().StringVar(&branch, "default-branch", "main", "Default branch name (required when --github is set)")
	cmd.Flags().StringVar(&github, "github", "", "GitHub repository to mirror (owner/repository)")
	return cmd
}
