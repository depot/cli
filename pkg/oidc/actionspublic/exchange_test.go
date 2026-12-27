package actionspublic

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/depot/cli/pkg/ci"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestRetrieveTokenForForkPullRequest(t *testing.T) {
	for _, tc := range []struct {
		name         string
		runnerName   string
		wantToken    string
		wantRequests int
	}{
		{name: "Depot CI", runnerName: ci.DepotCIRunnerName, wantToken: "", wantRequests: 0},
		{name: "Depot GitHub Actions runner", runnerName: "depot-0123456789", wantToken: "public-token", wantRequests: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eventPath := filepath.Join(t.TempDir(), "event.json")
			event := `{"repository":{"full_name":"base/repo"},"pull_request":{"head":{"repo":{"full_name":"fork/repo"}}}}`
			if err := os.WriteFile(eventPath, []byte(event), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("GITHUB_ACTIONS", "true")
			t.Setenv("GITHUB_RUN_ID", "1")
			t.Setenv("GITHUB_EVENT_NAME", "pull_request")
			t.Setenv("GITHUB_EVENT_PATH", eventPath)
			t.Setenv("DEPOT_ORG_ID", "org-1")
			t.Setenv("RUNNER_NAME", tc.runnerName)

			requests := 0
			original := http.DefaultTransport
			http.DefaultTransport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				body := "public-token"
				if req.URL.String() == ClaimEndpoint {
					body = `{"challengeCode":"code","exchangeURL":"https://issuer.invalid/exchange"}`
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = original })

			token, err := RetrieveToken(context.Background(), "https://depot.dev")
			if err != nil {
				t.Fatal(err)
			}
			if token != tc.wantToken || requests != tc.wantRequests {
				t.Fatalf("token = %q after %d requests, want %q after %d", token, requests, tc.wantToken, tc.wantRequests)
			}
		})
	}
}
