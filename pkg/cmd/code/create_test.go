package code

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"connectrpc.com/connect"
	gitv1 "github.com/depot/cli/pkg/proto/depot/git/v1"
	"github.com/depot/cli/pkg/proto/depot/git/v1/gitv1connect"
	"github.com/spf13/viper"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
)

func createServer(t *testing.T, handler func(*connect.Request[gitv1.CreateRequest]) (*gitv1.CreateResponse, error)) {
	t.Helper()
	server := httptest.NewServer(h2c.NewHandler(connect.NewUnaryHandler(
		gitv1connect.RepositoryServiceCreateProcedure,
		func(_ context.Context, req *connect.Request[gitv1.CreateRequest]) (*connect.Response[gitv1.CreateResponse], error) {
			if !strings.HasPrefix(req.Header().Get("User-Agent"), "depot-cli/") {
				t.Error("missing CLI user agent")
			}
			response, err := handler(req)
			if err != nil {
				return nil, err
			}
			return connect.NewResponse(response), nil
		}), &http2.Server{}))
	t.Cleanup(server.Close)
	t.Setenv("DEPOT_API_URL", server.URL)
}

// mirrorServer serves Create and PullUpstream, recording the order of calls.
func mirrorServer(t *testing.T, calls *[]string, create func(*gitv1.CreateRequest) (*gitv1.CreateResponse, error), pull func(*gitv1.PullUpstreamRequest) error) {
	t.Helper()
	mux := http.NewServeMux()
	mux.Handle(gitv1connect.RepositoryServiceCreateProcedure, connect.NewUnaryHandler(gitv1connect.RepositoryServiceCreateProcedure,
		func(_ context.Context, req *connect.Request[gitv1.CreateRequest]) (*connect.Response[gitv1.CreateResponse], error) {
			*calls = append(*calls, "create")
			response, err := create(req.Msg)
			if err != nil {
				return nil, err
			}
			return connect.NewResponse(response), nil
		}))
	mux.Handle(gitv1connect.RepositoryServicePullUpstreamProcedure, connect.NewUnaryHandler(gitv1connect.RepositoryServicePullUpstreamProcedure,
		func(_ context.Context, req *connect.Request[gitv1.PullUpstreamRequest]) (*connect.Response[gitv1.PullUpstreamResponse], error) {
			*calls = append(*calls, "pull "+req.Msg.Id)
			if req.Header().Get("Authorization") != "Bearer test-token" || req.Header().Get("X-Depot-Org") != "test-org" {
				t.Error("incorrect credential or organization on the pull")
			}
			if err := pull(req.Msg); err != nil {
				return nil, err
			}
			return connect.NewResponse(&gitv1.PullUpstreamResponse{}), nil
		}))
	server := httptest.NewServer(h2c.NewHandler(mux, &http2.Server{}))
	t.Cleanup(server.Close)
	t.Setenv("DEPOT_API_URL", server.URL)
}

func TestCreateGitHubMirror(t *testing.T) {
	for _, tc := range []struct {
		title, name, branch string
		extra               []string
	}{
		{"takes the GitHub name", "acme/widgets", "main", []string{"--default-branch", "main"}},
		{"takes a given name and branch", "mirrors/widgets", "trunk", []string{"mirrors/widgets", "--default-branch", "trunk"}},
		{"drops a clone suffix", "acme/widgets", "main", []string{"--github", "acme/widgets.git", "--default-branch", "main"}},
	} {
		t.Run(tc.title, func(t *testing.T) {
			var calls []string
			mirrorServer(t, &calls, func(req *gitv1.CreateRequest) (*gitv1.CreateResponse, error) {
				upstream := req.GetUpstream()
				if req.CanonicalName != tc.name || req.DefaultBranch != tc.branch || upstream.GetProvider() != gitv1.UpstreamProvider_UPSTREAM_PROVIDER_GITHUB ||
					upstream.GetOwner() != "acme" || upstream.GetName() != "widgets" || upstream.GetDefaultBranch() != tc.branch {
					t.Errorf("unexpected mirror creation request: %v", req)
				}
				return &gitv1.CreateResponse{Id: "repo-id"}, nil
			}, func(*gitv1.PullUpstreamRequest) error { return nil })
			args := append([]string{"repo", "create", "--github", "acme/widgets", "--org", "test-org", "--token", "test-token", "--output", "json"}, tc.extra...)
			out, err := execute(t, args...)
			if err != nil || fmt.Sprint(calls) != "[create pull repo-id]" {
				t.Fatalf("create mirror: output=%q err=%v calls=%v", out, err, calls)
			}
			var result map[string]string
			if err := json.Unmarshal([]byte(out), &result); err != nil {
				t.Fatal(err)
			}
			if len(result) != 5 || result["repositoryId"] != "repo-id" || result["name"] != tc.name || result["defaultBranch"] != tc.branch ||
				result["github"] != "acme/widgets" || result["cloneUrl"] != "https://test-org.code.depot.dev/"+tc.name {
				t.Fatalf("unexpected JSON result: %v", result)
			}
		})
	}
}

func TestCreateGitHubMirrorReportsAPullThatDidNotStart(t *testing.T) {
	var calls []string
	mirrorServer(t, &calls, func(*gitv1.CreateRequest) (*gitv1.CreateResponse, error) {
		return &gitv1.CreateResponse{Id: "repo-id"}, nil
	}, func(*gitv1.PullUpstreamRequest) error {
		return connect.NewError(connect.CodeUnavailable, errors.New("pull refused"))
	})
	out, err := execute(t, "repo", "create", "--github", "acme/widgets", "--default-branch", "main", "--org", "test-org", "--token", "test-token")
	if fmt.Sprint(calls) != "[create pull repo-id pull repo-id pull repo-id]" {
		t.Fatalf("expected one create and three pull attempts, got %v", calls)
	}
	if err == nil || out != "" || !strings.Contains(err.Error(), "created mirror acme/widgets (repo-id)") || !strings.Contains(err.Error(), "pull refused") {
		t.Fatalf("expected an error naming the created mirror, got %q %v", out, err)
	}
}

func execute(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := NewCmdCode()
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestCreateRepository(t *testing.T) {
	for _, tc := range []struct{ name, branch, output string }{
		{"widgets", "main", ""},
		{"team/service", "develop", "json"},
		{"team/café", "main", "json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			createServer(t, func(req *connect.Request[gitv1.CreateRequest]) (*gitv1.CreateResponse, error) {
				calls++
				if req.Header().Get("Authorization") != "Bearer test-token" || req.Header().Get("X-Depot-Org") != "test-org" {
					t.Error("incorrect credential or organization")
				}
				if req.Msg.CanonicalName != tc.name || req.Msg.DefaultBranch != tc.branch || req.Msg.ObjectFormat != gitv1.ObjectFormat_OBJECT_FORMAT_SHA1 || req.Msg.Upstream != nil {
					t.Errorf("unexpected standalone creation request: %v", req.Msg)
				}
				return &gitv1.CreateResponse{Id: "repo-id"}, nil
			})
			args := []string{"repo", "create", tc.name, "--org", "test-org", "--token", "test-token"}
			if tc.branch != "main" {
				args = append(args, "--default-branch", tc.branch)
			}
			if tc.output != "" {
				args = append(args, "--output", tc.output)
			}
			out, err := execute(t, args...)
			if err != nil || calls != 1 {
				t.Fatalf("create: output=%q err=%v calls=%d", out, err, calls)
			}
			if strings.Contains(out, "test-token") {
				t.Fatal("output leaked credentials")
			}
			if tc.output == "json" {
				var result map[string]string
				if err := json.Unmarshal([]byte(out), &result); err != nil {
					t.Fatal(err)
				}
				wantURL := "https://test-org.code.depot.dev/" + strings.ReplaceAll(tc.name, "é", "%C3%A9")
				if len(result) != 4 || result["repositoryId"] != "repo-id" || result["name"] != tc.name || result["defaultBranch"] != tc.branch || result["cloneUrl"] != wantURL {
					t.Fatalf("unexpected JSON result: %v", result)
				}
			} else if out != "Created widgets (repo-id)\nClone URL: https://test-org.code.depot.dev/widgets\n" {
				t.Fatalf("unexpected text output: %q", out)
			}
		})
	}
}

func TestCreateValidationDoesNotSendRequest(t *testing.T) {
	createServer(t, func(_ *connect.Request[gitv1.CreateRequest]) (*gitv1.CreateResponse, error) {
		t.Error("invalid arguments reached the server")
		return nil, connect.NewError(connect.CodeInternal, errors.New("unexpected request"))
	})
	for _, args := range [][]string{
		{"repo", "create"}, {"repo", "create", "a", "b"}, {"repo", "create", " "},
		{"repo", "create", "repo", "--default-branch", ""},
		{"repo", "create", "repo", "--output", "yaml"},
		{"repo", "create", "repo", "--org", ""},
		{"repo", "create", "--github", "widgets", "--default-branch", "main"}, {"repo", "create", "--github", "acme/", "--default-branch", "main"},
		{"repo", "create", "--github", "acme/widgets/extra", "--default-branch", "main"},
		{"repo", "create", "--github", ""},
		{"repo", "create", "--github", "acme/widgets"},
	} {
		t.Run(fmt.Sprint(args), func(t *testing.T) {
			out, err := execute(t, append(args, "--token", "test-token")...)
			if err == nil || out != "" {
				t.Fatalf("expected error without output, got %q %v", out, err)
			}
		})
	}
}

func TestCreateAuthenticationAndCurrentOrganization(t *testing.T) {
	oldOrg, oldToken := viper.Get("org_id"), viper.Get("api_token")
	t.Cleanup(func() { viper.Set("org_id", oldOrg); viper.Set("api_token", oldToken) })
	viper.Set("org_id", "current-org")
	viper.Set("api_token", "login-token")
	for _, tc := range []struct{ flag, env, want string }{
		{"flag-token", "env-token", "flag-token"},
		{"", "env-token", "env-token"},
		{"", "", "login-token"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			t.Setenv("DEPOT_TOKEN", tc.env)
			createServer(t, func(req *connect.Request[gitv1.CreateRequest]) (*gitv1.CreateResponse, error) {
				if req.Header().Get("Authorization") != "Bearer "+tc.want || req.Header().Get("X-Depot-Org") != "current-org" {
					t.Error("incorrect resolved identity")
				}
				return &gitv1.CreateResponse{Id: "created"}, nil
			})
			args := []string{"repo", "create", "sample"}
			if tc.flag != "" {
				args = append(args, "--token", tc.flag)
			}
			out, err := execute(t, args...)
			if err != nil || !strings.Contains(out, "https://current-org.code.depot.dev/sample") {
				t.Fatalf("create: %q %v", out, err)
			}
		})
	}
}

func TestCreateServerRejectionsAreNotRetried(t *testing.T) {
	for _, code := range []connect.Code{connect.CodeInvalidArgument, connect.CodeAlreadyExists, connect.CodePermissionDenied, connect.CodeUnauthenticated, connect.CodeUnavailable, connect.CodeDeadlineExceeded} {
		t.Run(code.String(), func(t *testing.T) {
			calls := 0
			createServer(t, func(_ *connect.Request[gitv1.CreateRequest]) (*gitv1.CreateResponse, error) {
				calls++
				return nil, connect.NewError(code, errors.New("server rejection"))
			})
			out, err := execute(t, "repo", "create", "sample", "--org", "test-org", "--token", "test-token", "--output", "json")
			if connect.CodeOf(err) != code || calls != 1 || out != "" {
				t.Fatalf("create: output=%q error=%v calls=%d", out, err, calls)
			}
		})
	}
}

func TestCreateRejectsMissingRepositoryID(t *testing.T) {
	createServer(t, func(_ *connect.Request[gitv1.CreateRequest]) (*gitv1.CreateResponse, error) {
		return &gitv1.CreateResponse{}, nil
	})
	out, err := execute(t, "repo", "create", "sample", "--org", "test-org", "--token", "test-token")
	if err == nil || !strings.Contains(err.Error(), "check whether it was created") || out != "" {
		t.Fatalf("create: %q %v", out, err)
	}
}

// turnSandbox is an agent session's sandbox: a turn token URL, a cache token, and no login or organization.
func turnSandbox(t *testing.T, subject string) string {
	t.Helper()
	claims, _ := json.Marshal(map[string]any{"sub": subject, "exp": 4102444800})
	token := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
	turn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, `{"value":%q}`, token)
	}))
	t.Cleanup(turn.Close)
	oldOrg, oldToken := viper.Get("org_id"), viper.Get("api_token")
	t.Cleanup(func() { viper.Set("org_id", oldOrg); viper.Set("api_token", oldToken) })
	viper.Set("org_id", "")
	viper.Set("api_token", "")
	for name, value := range map[string]string{
		"DEPOT_API_TOKEN_URL": turn.URL, "DEPOT_CACHE_TOKEN": "cache-token",
		"DEPOT_TOKEN": "", "DEPOT_JIT_TOKEN": "", "DEPOT_RUN_TOKEN_URL": "", "DEPOT_ORG_ID": "",
	} {
		t.Setenv(name, value)
	}
	return token
}

func TestCreateInAnAgentTurnCallsAsTheTurnInItsOrganization(t *testing.T) {
	token := turnSandbox(t, "spiffe://depot.dev/org/turn-org/sandbox/sandbox-1")
	createServer(t, func(req *connect.Request[gitv1.CreateRequest]) (*gitv1.CreateResponse, error) {
		if req.Header().Get("Authorization") != "Bearer "+token || req.Header().Get("X-Depot-Org") != "turn-org" {
			t.Error("not called as the turn in its organization")
		}
		return &gitv1.CreateResponse{Id: "created"}, nil
	})
	out, err := execute(t, "repo", "create", "sample")
	if err != nil || out != "Created sample (created)\nClone URL: https://turn-org.code.depot.dev/sample\n" {
		t.Fatalf("create: %q %v", out, err)
	}
}

func TestCreateInAnAgentTurnNeedsAnOrganizationItCanName(t *testing.T) {
	for _, subject := range []string{"", "spiffe://depot.dev/service/api", "spiffe://depot.dev/org/bad_org/sandbox/s"} {
		turnSandbox(t, subject)
		createServer(t, func(_ *connect.Request[gitv1.CreateRequest]) (*gitv1.CreateResponse, error) {
			t.Error("reached the server without an organization for the clone URL")
			return nil, connect.NewError(connect.CodeInternal, errors.New("unexpected request"))
		})
		out, err := execute(t, "repo", "create", "sample")
		if err == nil || !strings.Contains(err.Error(), "organization is required") || out != "" {
			t.Fatalf("%q: %q %v", subject, out, err)
		}
	}
}

func TestCreateRefusedInAnAgentTurnKeepsTheAPIsWords(t *testing.T) {
	turnSandbox(t, "spiffe://depot.dev/org/turn-org/sandbox/sandbox-1")
	createServer(t, func(_ *connect.Request[gitv1.CreateRequest]) (*gitv1.CreateResponse, error) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("This Depot API call can't be made as a Depot agent turn's sender yet"))
	})
	_, err := execute(t, "repo", "create", "sample")
	if connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "can't be made as a Depot agent turn's sender yet") || !strings.Contains(err.Error(), "agent turn's token") {
		t.Fatalf("err = %v, want the API's refusal and the turn hint", err)
	}
}

func TestAnAgentTurnWithoutItsTokenSendsNothing(t *testing.T) {
	turnSandbox(t, "spiffe://depot.dev/org/turn-org/sandbox/sandbox-1")
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	t.Cleanup(down.Close)
	t.Setenv("DEPOT_API_TOKEN_URL", down.URL)
	api := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("called without the turn's token") }))
	t.Cleanup(api.Close)
	t.Setenv("DEPOT_API_URL", api.URL)
	for _, args := range [][]string{{"repo", "list"}, {"repo", "create", "sample"}, {"repo", "create", "sample", "--org", "turn-org"}, {"ruleset", "list", "--repo", "repo1"}} {
		out, err := execute(t, args...)
		if err == nil || !strings.Contains(err.Error(), "could not get this agent session's token") || out != "" {
			t.Fatalf("%v: %q %v", args, out, err)
		}
	}
}
