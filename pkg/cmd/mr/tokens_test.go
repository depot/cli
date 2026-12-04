package mr

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
	gitv1 "github.com/depot/cli/pkg/proto/depot/git/v1"
	"github.com/depot/cli/pkg/proto/depot/git/v1/gitv1connect"
	"github.com/spf13/viper"
)

// executeInJob runs a command as a CI step does: a token in DEPOT_TOKEN, no login, no flags, no organization.
func executeInJob(t *testing.T, args ...string) (string, error) {
	t.Helper()
	return executeAs(t, "local-test-token", args...)
}

func executeAs(t *testing.T, token string, args ...string) (string, error) {
	t.Helper()
	viper.Set("org_id", "")
	t.Cleanup(viper.Reset)
	t.Setenv("DEPOT_TOKEN", token)
	cmd := NewCmdMR()
	cmd.SilenceErrors, cmd.SilenceUsage = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

// orgless serves a repository lookup that must arrive with the token and no organization header.
func orgless[Req, Resp any](t *testing.T, mux *http.ServeMux, path string, f func(*Req) (*Resp, error)) {
	t.Helper()
	mux.Handle(path, connect.NewUnaryHandler(path, func(_ context.Context, req *connect.Request[Req]) (*connect.Response[Resp], error) {
		if req.Header().Get("Authorization") != "Bearer local-test-token" || req.Header().Get("X-Depot-Org") != "" {
			t.Errorf("%s: want the token and no organization, got organization %q", path, req.Header().Get("X-Depot-Org"))
		}
		response, err := f(req.Msg)
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(response), nil
	}))
}

func TestTokenFromEnvironmentNeedsNoSelectedOrganization(t *testing.T) {
	for _, tc := range []struct {
		name, remote string
		resolved     *gitv1.Repository
		listing      error
	}{
		{"Depot remote", "https://code.depot.dev/widgets", &gitv1.Repository{Id: "opaque-id", OrgId: "test-org"}, nil},
		{"GitHub mirror listed", "https://github.com/acme/widgets.git", nil, nil},
		// A CI job checks out the GitHub repository and may not list: the mirror is found under its GitHub name.
		{"Depot remote beside a fork", "https://code.depot.dev/widgets", &gitv1.Repository{Id: "opaque-id", OrgId: "test-org"}, connect.NewError(connect.CodeUnauthenticated, errors.New("Invalid token"))},
		{"GitHub mirror by name", "https://github.com/Acme/Widgets.git", mirror("opaque-id", "acme/widgets"), connect.NewError(connect.CodeUnauthenticated, errors.New("Invalid token"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			head := checkout(t)
			runGit(t, "remote", "add", "origin", tc.remote)
			if strings.HasPrefix(tc.name, "Depot remote beside") {
				runGit(t, "remote", "add", "fork", "https://github.com/someone/widgets.git")
			}
			mux := apiServer(t)
			orgless(t, mux, gitv1connect.RepositoryServiceResolveProcedure, func(req *gitv1.ResolveRequest) (*gitv1.ResolveResponse, error) {
				if name := req.Repository.GetName(); tc.resolved == nil || (name != "widgets" && name != "Acme/Widgets") {
					t.Errorf("unexpected lookup by name: %v", req)
				}
				return &gitv1.ResolveResponse{Repository: tc.resolved}, nil
			})
			// Once a Depot remote has named the organization, the listing carries it.
			list := orgless[gitv1.ListRequest, gitv1.ListResponse]
			if strings.HasPrefix(tc.name, "Depot remote beside") {
				list = rpc[gitv1.ListRequest, gitv1.ListResponse]
			}
			list(t, mux, gitv1connect.RepositoryServiceListProcedure, func(*gitv1.ListRequest) (*gitv1.ListResponse, error) {
				return &gitv1.ListResponse{Repositories: []*gitv1.Repository{mirror("opaque-id", "acme/widgets")}}, tc.listing
			})
			// rpc refuses any merge request call that does not carry the organization the lookup named.
			created := expectCreate(t, mux, "opaque-id")
			repos := mrServer(t, mux, head)
			commands := append([][]string{{"create", "--title", "Test change"}}, branchCommands...)
			for _, args := range commands {
				if out, err := executeInJob(t, args...); err != nil || !strings.Contains(out, "mr_1") {
					t.Fatalf("%v: %q %v", args, out, err)
				}
			}
			if *created != 1 || len(*repos) != len(branchCommands) {
				t.Fatalf("%d creates, lookups used %v", *created, *repos)
			}
		})
	}
}

func TestRefusedListingNeverTrustsANameThatMirrorsAnotherRepository(t *testing.T) {
	checkout(t)
	runGit(t, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	mux := apiServer(t)
	orgless(t, mux, gitv1connect.RepositoryServiceResolveProcedure, func(*gitv1.ResolveRequest) (*gitv1.ResolveResponse, error) {
		return &gitv1.ResolveResponse{Repository: mirror("opaque-id", "other/widgets")}, nil
	})
	refuseListing(t, mux)
	out, err := executeInJob(t, "list")
	if err == nil || out != "" || !strings.Contains(err.Error(), "existing mirror lookup failed (unauthenticated)") {
		t.Fatalf("got %q, %v", out, err)
	}
}

// The mirror may carry another Depot name, so a fork that does resolve by name is not taken for it.
func TestRefusedListingNeverPicksOneRemoteOfSeveral(t *testing.T) {
	checkout(t)
	runGit(t, "remote", "add", "origin", "https://github.com/acme/widgets.git")
	runGit(t, "remote", "add", "fork", "https://github.com/someone/widgets.git")
	mux := apiServer(t)
	// The fork names the organization, so the lookup after it may carry that organization.
	path := gitv1connect.RepositoryServiceResolveProcedure
	mux.Handle(path, connect.NewUnaryHandler(path, func(_ context.Context, req *connect.Request[gitv1.ResolveRequest]) (*connect.Response[gitv1.ResolveResponse], error) {
		if req.Msg.Repository.GetName() != "someone/widgets" {
			return nil, connect.NewError(connect.CodeNotFound, errors.New("repository not found"))
		}
		return connect.NewResponse(&gitv1.ResolveResponse{Repository: mirror("fork-id", "someone/widgets")}), nil
	}))
	refuseListing(t, mux)
	out, err := executeInJob(t, "list")
	if err == nil || out != "" || !strings.Contains(err.Error(), "existing mirror lookup failed (unauthenticated)") {
		t.Fatalf("got %q, %v", out, err)
	}
}

func refuseListing(t *testing.T, mux *http.ServeMux) {
	t.Helper()
	orgless(t, mux, gitv1connect.RepositoryServiceListProcedure, func(*gitv1.ListRequest) (*gitv1.ListResponse, error) {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("Invalid token"))
	})
}

func TestRefusedLookupWithNoOrganizationPointsAtOrg(t *testing.T) {
	checkout(t)
	runGit(t, "remote", "add", "origin", "https://code.depot.dev/widgets")
	orgless(t, apiServer(t), gitv1connect.RepositoryServiceResolveProcedure, func(*gitv1.ResolveRequest) (*gitv1.ResolveResponse, error) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("Permission denied"))
	})
	out, err := executeInJob(t, "list")
	if err == nil || out != "" || !strings.Contains(err.Error(), "permission_denied") || !strings.Contains(err.Error(), "--org") {
		t.Fatalf("got %q, %v", out, err)
	}
}

func TestMissingTokenNamesTheTokensThatWork(t *testing.T) {
	for _, name := range []string{"DEPOT_JIT_TOKEN", "DEPOT_CACHE_TOKEN", "DEPOT_RUN_TOKEN_URL", "DEPOT_API_TOKEN_URL"} {
		t.Setenv(name, "")
	}
	mux := apiServer(t)
	mux.HandleFunc("/", func(http.ResponseWriter, *http.Request) { t.Error("unexpected API request") })
	out, err := executeAs(t, "", "view", "--id", "mr_1")
	if out != "" || err == nil {
		t.Fatalf("got %q, %v", out, err)
	}
	for _, want := range []string{"depot login", "user token", "organization token", "CI job token", "--token", "DEPOT_TOKEN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error does not name %q: %v", want, err)
		}
	}
}

func TestViewerNamesWhatTheTokenActsAs(t *testing.T) {
	for _, tc := range []struct {
		kind code.MergeRequestActor_Kind
		want string
	}{
		{code.MergeRequestActor_KIND_CI_JOB, "CI job: .depot/workflows/ci.yml (Depot CI)\nOrganization: test-org\n"},
		{code.MergeRequestActor_KIND_ORGANIZATION_TOKEN, "Organization token: .depot/workflows/ci.yml (Depot CI)\nOrganization: test-org\n"},
		{code.MergeRequestActor_KIND_SYSTEM, "System: .depot/workflows/ci.yml (Depot CI)\nOrganization: test-org\n"},
		{code.MergeRequestActor_KIND_APP, "App: .depot/workflows/ci.yml (Depot CI)\nOrganization: test-org\n"},
		{code.MergeRequestActor_Kind(99), ""},
	} {
		t.Run(tc.kind.String(), func(t *testing.T) {
			t.Chdir(t.TempDir())
			rpc(t, apiServer(t), codev1beta2connect.MergeRequestServiceGetViewerProcedure, func(*code.GetViewerRequest) (*code.GetViewerResponse, error) {
				return &code.GetViewerResponse{OrgId: "test-org", Viewer: &code.MergeRequestActor{Kind: tc.kind, Id: ".depot/workflows/ci.yml", DisplayName: "Depot CI"}}, nil
			})
			out, err := executeWithoutRepo(t, "viewer")
			if out != tc.want || (err == nil) != (tc.want != "") {
				t.Fatalf("got %q, %v", out, err)
			}
			if err != nil && !strings.Contains(err.Error(), "no authenticated identity") {
				t.Fatalf("unknown kind: %v", err)
			}
		})
	}
}

func TestRefusalShowsTheMessageOfTheAPI(t *testing.T) {
	head := checkout(t)
	mux := apiServer(t)
	getRPC(t, mux, fixture(head), "feature")
	const refusal = "an organization token cannot approve a merge request"
	rpc(t, mux, codev1beta2connect.MergeRequestServiceApproveMergeRequestProcedure, func(*code.ApproveMergeRequestRequest) (*code.ApproveMergeRequestResponse, error) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New(refusal))
	})
	out, err := execute(t, "approve")
	if out != "" || connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), refusal) {
		t.Fatalf("got %q, %v", out, err)
	}
}
