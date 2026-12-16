package coderepo

import (
	"fmt"
	"os/exec"
	"strings"

	"connectrpc.com/connect"
	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/gitremote"
	gitv1 "github.com/depot/cli/pkg/proto/depot/git/v1"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"
)

type Remote struct {
	Name, Org string
	GitHub    bool
	// Path is a GitHub remote's owner/name as written: Name is lowercased, and a Depot name lookup is not.
	Path string
}

func ParseRemote(raw string) (Remote, bool) {
	// A local path containing a colon or @ is not an scp-style remote.
	if !strings.Contains(raw, "://") {
		prefix, _, _ := strings.Cut(raw, ":")
		if strings.ContainsAny(prefix, "/\\") {
			return Remote{}, false
		}
	}
	host, path, ok := gitremote.SplitURL(raw)
	if !ok {
		return Remote{}, false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	path = strings.Trim(path, "/")
	if path == "" || strings.ContainsAny(path, "?#\\\r\n\t") {
		return Remote{}, false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return Remote{}, false
		}
	}
	if host == "github.com" {
		if strings.HasSuffix(strings.ToLower(path), ".git") {
			path = path[:len(path)-4]
		}
		parts := strings.Split(path, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return Remote{}, false
		}
		return Remote{Name: strings.ToLower(path), GitHub: true, Path: path}, true
	}
	if host == "code.depot.dev" {
		return Remote{Name: path}, true
	}
	if org, ok := strings.CutSuffix(host, ".code.depot.dev"); ok && org != "" && !strings.Contains(org, ".") {
		return Remote{Name: path, Org: org}, true
	}
	return Remote{}, false
}

func repositoryInferenceError(reason string) error {
	return fmt.Errorf("cannot infer Depot repository: %s; use --repo for MR commands or --id for repository commands with the Depot repository ID", reason)
}

func repositoryLookupError(operation string, err error) error {
	// Do not echo server messages or Git URLs: either can contain credentials.
	return fmt.Errorf("%s failed (%s); check --org and repository access", operation, connect.CodeOf(err))
}

const selectOrganization = "select an organization with --org or `depot org switch`"

func Infer(cmd *cobra.Command, org, token, remoteURL string) (string, error) {
	if org == "" {
		return "", repositoryInferenceError(selectOrganization)
	}
	id, _, err := InferOrg(cmd, org, token, remoteURL)
	return id, err
}

// InferOrg is Infer that also runs with no organization selected. The API then answers for the token's own
// organization, which an organization token or a CI job token always has, and InferOrg returns it.
func InferOrg(cmd *cobra.Command, org, token, remoteURL string) (string, string, error) {
	repo, err := InferRepository(cmd, org, token, remoteURL)
	return repo.GetId(), repo.GetOrgId(), err
}

// InferRepository resolves a checkout to its canonical repository, including GitHub mirrors.
func InferRepository(cmd *cobra.Command, org, token, remoteURL string) (*gitv1.Repository, error) {
	var urls []string
	if remoteURL != "" {
		urls = []string{remoteURL}
	} else {
		var err error
		urls, err = remoteURLs(cmd)
		if err != nil {
			return nil, repositoryInferenceError("cannot read Git remotes from this checkout")
		}
	}
	var remotes []Remote
	seen := make(map[Remote]bool)
	for _, raw := range urls {
		remote, ok := ParseRemote(raw)
		key := remote
		key.Path = ""
		if !ok || seen[key] {
			continue
		}
		if org == "" {
			org = remote.Org
		}
		if remote.Org != "" && remote.Org != org {
			return nil, repositoryInferenceError("a Depot remote belongs to a different organization; check --org")
		}
		seen[key] = true
		remotes = append(remotes, remote)
	}
	if len(remotes) == 0 {
		return nil, repositoryInferenceError("no supported Git remotes found")
	}

	client := api.NewGitRepositoryClient()
	var target *gitv1.Repository
	selectTarget := func(repo *gitv1.Repository) error {
		if repo.GetId() == "" {
			return repositoryInferenceError("no matching repository in the selected organization")
		}
		if org == "" {
			org = repo.OrgId
		}
		if org == "" {
			return repositoryInferenceError(selectOrganization)
		}
		if repo.OrgId != org {
			return repositoryInferenceError("resolved repository does not belong to the selected organization; check --org")
		}
		if target != nil && target.Id != repo.Id {
			return repositoryInferenceError("multiple repositories match the Git remotes")
		}
		target = repo
		return nil
	}
	for _, remote := range remotes {
		if remote.GitHub {
			continue
		}
		resp, err := client.Resolve(cmd.Context(), request(token, org, &gitv1.ResolveRequest{
			Repository: &gitv1.RepositorySelector{Value: &gitv1.RepositorySelector_Name{Name: remote.Name}},
		}))
		if err != nil {
			return nil, repositoryInferenceError(repositoryLookupError("repository lookup", err).Error())
		}
		if err := selectTarget(resp.Msg.Repository); err != nil {
			return nil, err
		}
	}

	depotTarget := target
	// A Depot remote that resolves to this upstream already identifies the
	// mirror, including when its canonical name differs from its GitHub name.
	var unmatched []string
	paths := make(map[string]string)
	for _, remote := range remotes {
		if remote.GitHub && !matchesUpstream(target, remote.Name) {
			unmatched = append(unmatched, remote.Name)
			paths[remote.Name] = remote.Path
		}
	}
	if len(unmatched) > 0 {
		matched := make(map[string]bool)
		pageToken := ""
		seenPages := make(map[string]bool)
		for {
			resp, err := client.List(cmd.Context(), request(token, org, &gitv1.ListRequest{
				PageSize: proto.Int32(500), PageToken: proto.String(pageToken),
			}))
			if err != nil {
				// Listing requires owner access. A directly resolved Depot remote
				// remains usable by members without permission to discover mirrors.
				// A CI job is refused the listing as unauthenticated, though its token resolved the Depot remote.
				code := connect.CodeOf(err)
				refused := code == connect.CodePermissionDenied || code == connect.CodeUnauthenticated
				if depotTarget != nil && refused {
					return depotTarget, nil
				}
				// Neither may list, but both resolve a mirror that kept its GitHub name. One remote that does not
				// resolve could be the real mirror under another name, so all of them must.
				if target == nil && refused {
					for _, name := range unmatched {
						named, err := client.Resolve(cmd.Context(), request(token, org, &gitv1.ResolveRequest{
							Repository: &gitv1.RepositorySelector{Value: &gitv1.RepositorySelector_Name{Name: paths[name]}},
						}))
						if err != nil || !matchesUpstream(named.Msg.Repository, name) {
							target = nil
							break
						}
						if err := selectTarget(named.Msg.Repository); err != nil {
							return nil, err
						}
					}
					if target != nil {
						return target, nil
					}
				}
				return nil, repositoryInferenceError(repositoryLookupError("existing mirror lookup", err).Error())
			}
			for _, repo := range resp.Msg.Repositories {
				for _, name := range unmatched {
					if matchesUpstream(repo, name) {
						if err := selectTarget(repo); err != nil {
							return nil, err
						}
						matched[name] = true
					}
				}
			}
			pageToken = resp.Msg.GetNextPageToken()
			if pageToken == "" {
				break
			}
			if seenPages[pageToken] {
				return nil, repositoryInferenceError("mirror listing returned a repeated page token")
			}
			seenPages[pageToken] = true
		}
		// Extra GitHub remotes may be personal forks without a Depot mirror.
		// They do not invalidate a target another remote resolved.
		if depotTarget == nil && len(matched) == 0 {
			return nil, repositoryInferenceError("no existing Depot mirror matches a GitHub remote in the selected organization")
		}
	}
	return target, nil
}

func matchesUpstream(repo *gitv1.Repository, name string) bool {
	upstream := repo.GetUpstream()
	return upstream.GetProvider() == gitv1.UpstreamProvider_UPSTREAM_PROVIDER_GITHUB &&
		strings.EqualFold(upstream.GetOwner()+"/"+upstream.GetName(), name)
}

func request[T any](token, org string, message *T) *connect.Request[T] {
	return api.WithAuthenticationAndOrg(connect.NewRequest(message), token, org)
}
func git(cmd *cobra.Command, args ...string) (string, error) {
	out, err := exec.CommandContext(cmd.Context(), "git", args...).Output()
	return strings.TrimSpace(string(out)), err
}

func remoteURLs(cmd *cobra.Command) ([]string, error) {
	names, err := git(cmd, "remote")
	if err != nil {
		return nil, err
	}
	var urls []string
	for _, name := range strings.Fields(names) {
		raw, err := git(cmd, "remote", "get-url", "--all", "--", name)
		if err == nil {
			urls = append(urls, strings.Split(raw, "\n")...)
		}
	}
	return urls, nil
}
