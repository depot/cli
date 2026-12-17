package release

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAssetSharing(t *testing.T) {
	// depot/api docs/release-sharing.json (DEP-10664)
	data, err := os.ReadFile("testdata/release-sharing.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures struct {
		GetReleaseResponse                    []json.RawMessage
		SetReleaseAssetSharingResponse        []json.RawMessage
		CreateReleaseWithSharedAssetsResponse json.RawMessage
	}
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DEPOT_TOKEN", "job")
	for _, tc := range []struct {
		args   string
		detail int
		writes int32
		status int
		want   string
	}{
		{"view v1 -o json", 1, 0, 0, "https://dl.depot.dev/"},
		{"view v1", 2, 0, 0, "Public by product policy"},
		{"view v1", 5, 0, 0, "Unknown"},
		{"assets share v1 --dry-run -o json", 0, 1, 0, `"preview"`},
		{"assets share v1", 0, 1, 0, "Public"},
		{"assets share v1", 1, 1, 0, "Public"},
		{"assets unshare v1", 1, 1, 0, "Private"},
		{"assets unshare v1", 0, 1, 0, "Private"},
		{"assets unshare v1", 2, 0, 400, "Public by product policy"},
		{"assets share v1", 5, 0, 400, "unavailable"},
		{"create v1 --draft --share-assets", 0, 1, 0, "Created release v1"},
		{"assets share v1", 0, 1, 404, "404"},
		{"assets share v1", 0, 1, 403, "403"},
		{"assets share v1", 0, 1, 412, "check release view"},
		{"assets share v1", 0, 1, 501, "unavailable"},
		{"create v1 --draft --share-assets -o json", 0, 1, 0, "REASON_SHARED_DRAFT"},
		{"create v1 --draft --share-assets", 0, 1, 501, "unavailable"},
		{"create v1 --share-assets", 0, 0, 400, "requires"},
	} {
		t.Run(tc.args, func(t *testing.T) {
			var writes atomic.Int32
			const root = "/api/v3/repos/team/service"
			const row = `{"tag_name":"v1","id":42,"node_id":"r"}`
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer job" {
					t.Error("wrong token")
				}
				switch r.Method + " " + r.URL.Path {
				case "GET " + root:
					fmt.Fprint(w, `{"node_id":"repo"}`)
				case "GET " + root + "/releases":
					fmt.Fprint(w, "["+row+"]")
				case "GET " + root + "/releases/42":
					fmt.Fprint(w, row)
				case "POST " + releaseService + "GetRelease":
					w.Write(fixtures.GetReleaseResponse[tc.detail])
				case "POST " + releaseService + "SetReleaseAssetSharing", "POST " + releaseService + "CreateReleaseWithSharedAssets":
					writes.Add(1)
					var req struct {
						Release                                     *sharedRelease
						RepositoryID, ReleaseID, Action, ScopeToken string
						DryRun                                      bool
					}
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					response := fixtures.CreateReleaseWithSharedAssetsResponse
					if strings.HasPrefix(tc.args, "create") {
						if req.Release == nil || req.Release.RepositoryID != "repo" || req.Release.TagName != "v1" || !req.Release.Draft {
							t.Errorf("bad create %+v", req)
						}
					} else {
						idx := 1
						if req.DryRun {
							idx = 0
						} else if strings.Contains(tc.args, "unshare") {
							idx = 2
						}
						if req.RepositoryID != "repo" || req.ReleaseID != "r" || req.ScopeToken != []string{"a", "b"}[tc.detail] || req.Action != actionPrefix+strings.ToUpper(strings.Fields(tc.args)[1]) || req.DryRun != strings.Contains(tc.args, "--dry-run") {
							t.Errorf("bad action %+v", req)
						}
						response = fixtures.SetReleaseAssetSharingResponse[idx]
					}
					if tc.status != 0 {
						w.WriteHeader(tc.status)
						code := map[int]string{404: "not_found", 403: "permission_denied", 412: "failed_precondition", 501: "unimplemented"}[tc.status]
						fmt.Fprintf(w, `{"code":%q,"message":"refused"}`, code)
						return
					}
					w.Write(response)
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			t.Setenv("DEPOT_API_URL", server.URL)
			out, err := run(strings.Fields(tc.args)...)
			if (err != nil) != (tc.status != 0) || writes.Load() != tc.writes || !strings.Contains(fmt.Sprint(out, err), tc.want) {
				t.Fatalf("writes %d, output %q, err %v", writes.Load(), out, err)
			}
		})
	}
}

func TestViewOptionalSharing(t *testing.T) {
	for _, status := range []int{200, 403, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v3/repos/team/service/releases/42":
					fmt.Fprint(w, `{"id":42,"node_id":"r","tag_name":"v1"}`)
				case "/api/v3/repos/team/service":
					fmt.Fprint(w, `{"node_id":"repo"}`)
				case releaseService + "GetRelease":
					w.WriteHeader(status)
					fmt.Fprint(w, `{"release":{"id":"r","repositoryId":"repo","tagName":"v1"},"assetSharing":{"effective":{"reason":"REASON_NO_POLICY"}}}`)
				default:
					t.Error(r.URL.Path)
				}
			}))
			defer server.Close()
			t.Setenv("DEPOT_API_URL", server.URL)
			t.Setenv("DEPOT_TOKEN", "job")
			out, err := run("view", "--number", "42", "-o", "json")
			var got struct {
				ID           int
				AssetSharing *sharing
			}
			if err != nil || json.Unmarshal([]byte(out), &got) != nil || got.ID != 42 || (got.AssetSharing != nil) != (status == 200) {
				t.Fatalf("%s %v", out, err)
			}
			if s := got.AssetSharing; s != nil && (s.Files == nil || s.AllowedActions == nil) {
				t.Error(out)
			}
		})
	}
}
