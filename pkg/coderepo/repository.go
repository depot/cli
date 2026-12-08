package coderepo

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/depot/cli/pkg/api"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
)

type Repository struct {
	RepositoryID  string `json:"repositoryId"`
	OrgID         string `json:"orgId"`
	Name          string `json:"name"`
	DefaultBranch string `json:"defaultBranch"`
	CloneURL      string `json:"cloneUrl"`
	WebURL        string `json:"webUrl"`
}

var (
	identityPattern = regexp.MustCompile(`^[a-zA-Z0-9-]+$`)
	// linkIDPattern admits the IDs an address is built from: merge request IDs carry an underscore.
	linkIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
)

func Describe(org string, repo *code.Repository) (Repository, error) {
	if !identityPattern.MatchString(repo.GetRepositoryId()) || !identityPattern.MatchString(org) || repo.GetName() == "" || strings.ContainsFunc(repo.GetDefaultBranch(), unicode.IsControl) {
		return Repository{}, fmt.Errorf("repository lookup returned an invalid identity")
	}
	for _, part := range strings.Split(repo.Name, "/") {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, "\\") || strings.ContainsFunc(part, unicode.IsControl) {
			return Repository{}, fmt.Errorf("repository lookup returned an invalid name")
		}
	}
	return Repository{repo.RepositoryId, org, repo.Name, repo.DefaultBranch,
		(&url.URL{Scheme: "https", Host: org + ".code.depot.dev", Path: "/" + repo.Name}).String(),
		webURL(org, repo.RepositoryId)}, nil
}

func webURL(org, repositoryID string) string {
	return (&url.URL{Scheme: "https", Host: "depot.dev", Path: "/orgs/" + org + "/code/repositories/" + repositoryID}).String()
}

// MergeRequestWebURL is the dashboard address of a merge request, or "" when an ID is not one the dashboard routes.
func MergeRequestWebURL(org, repositoryID, mergeRequestID string) string {
	for _, id := range []string{org, repositoryID, mergeRequestID} {
		if !linkIDPattern.MatchString(id) {
			return ""
		}
	}
	return webURL(org, repositoryID) + "/changes/" + mergeRequestID
}

func Lookup(ctx context.Context, org, token, id, name string) (Repository, error) {
	req := &code.GetRepositoryRequest{Lookup: &code.GetRepositoryRequest_Name{Name: name}}
	if id != "" {
		req.Lookup = &code.GetRepositoryRequest_RepositoryId{RepositoryId: id}
	}
	res, err := api.NewCodeClient().GetRepository(ctx, request(token, org, req))
	if err != nil {
		return Repository{}, repositoryLookupError("repository lookup", err)
	}
	if id != "" && res.Msg.GetRepository().GetRepositoryId() != id {
		return Repository{}, fmt.Errorf("repository lookup returned a different repository")
	}
	return Describe(org, res.Msg.Repository)
}
