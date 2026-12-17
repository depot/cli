package mr

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	rpcpath "github.com/depot/cli/pkg/proto/depot/code/v1beta2/codev1beta2connect"
)

func TestArtifactScreenshots(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("failCompletion=%t", fail), func(t *testing.T) {
			mux := apiServer(t)
			getRPC(t, mux, fixture("tip"), "feature")
			const untouched = "\n`![a](a.png)`\n\n```md\n![a](a.png)\n```\n[link](a.png) ![](secret.png) ![](https://example.org/a.png)\n"
			const source = "![a](./a.png \"title\") ![](a.png) ![b][id]\n\n[id]: b%20c.jpg\n" + untouched
			path := bodyFile(t, source)
			for _, p := range []string{"a.png", "b c.jpg", "secret.png"} {
				if err := os.WriteFile(filepath.Join(filepath.Dir(path), p), []byte(p), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var puts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				puts.Add(1)
				if r.Header.Get("Expect") != "100-continue" {
					t.Error("expected signature check before sending body")
				}
				if r.URL.Path == "/expired" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				data, _ := io.ReadAll(r.Body)
				if r.Method != "PUT" || string(data) != "b c.jpg" || r.ContentLength != 7 || r.Header.Get("Authorization") != "" || r.Header.Get("X-Signed") != "yes" {
					t.Errorf("unexpected transfer %q %v", data, r.Header)
				}
			}))
			defer server.Close()
			begins := 0
			rpc(t, mux, rpcpath.MergeRequestServiceBeginMergeRequestArtifactAssetUploadsProcedure, func(r *code.BeginMergeRequestArtifactAssetUploadsRequest) (*code.BeginMergeRequestArtifactAssetUploadsResponse, error) {
				begins++
				if r.RepositoryId != "repo" || r.MergeRequestId != "mr_1" || r.GetName() != "checkout" || len(r.Files) != 3-begins {
					return nil, fmt.Errorf("unexpected begin %v", r)
				}
				f := r.Files[len(r.Files)-1]
				if f.Filename != "b c.jpg" || f.MediaType != "image/jpeg" || f.Size != 7 || f.Sha256 != fmt.Sprintf("%x", sha256.Sum256([]byte("b c.jpg"))) {
					t.Errorf("bad metadata %v", f)
				}
				upload := &code.MergeRequestArtifactAssetUpload{AssetId: "new", UploadUrl: server.URL + "/fresh", Headers: map[string]string{"X-Signed": "yes"}}
				resp := &code.BeginMergeRequestArtifactAssetUploadsResponse{}
				if begins == 1 {
					if r.Files[0].Filename != "a.png" {
						t.Error("wrong first file")
					}
					resp.Uploads = append(resp.Uploads, &code.MergeRequestArtifactAssetUpload{AssetId: "reuse"})
					upload.AssetId = "old"
					upload.UploadUrl = server.URL + "/expired"
				}
				resp.Uploads = append(resp.Uploads, upload)
				return resp, nil
			})
			const prefix = "https://depot.dev/api/code/mr-artifact-assets/test-org/repo/"
			rpc(t, mux, rpcpath.MergeRequestServiceCompleteMergeRequestArtifactAssetUploadsProcedure, func(r *code.CompleteMergeRequestArtifactAssetUploadsRequest) (*code.CompleteMergeRequestArtifactAssetUploadsResponse, error) {
				if strings.Join(r.AssetIds, ",") != "reuse,new" || r.GetName() != "checkout" || puts.Load() != 2 {
					t.Errorf("bad completion %v, puts %d", r, puts.Load())
				}
				if fail {
					return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("verification failed"))
				}
				return &code.CompleteMergeRequestArtifactAssetUploadsResponse{Urls: []string{prefix + "reuse", prefix + "new"}}, nil
			})
			rpc(t, mux, rpcpath.MergeRequestServiceUpdateMergeRequestArtifactProcedure, func(r *code.UpdateMergeRequestArtifactRequest) (*code.UpdateMergeRequestArtifactResponse, error) {
				want := "![a](" + prefix + "reuse \"title\") ![](" + prefix + "reuse) ![b][id]\n\n[id]: " + prefix + "new\n" + untouched
				if fail || r.GetBody() != want {
					t.Errorf("unexpected publication %q", r.GetBody())
				}
				return &code.UpdateMergeRequestArtifactResponse{Artifact: report(2)}, nil
			})
			_, err := execute(t, "artifact", "publish", "feature", "--name", "checkout", "--body-file", path, "--attach", "a.png", "--attach", "./a.png", "--attach", "b c.jpg")
			if fail && (err == nil || !strings.Contains(err.Error(), "verification failed")) || !fail && err != nil {
				t.Fatalf("publish: %v", err)
			}
			if got, err := os.ReadFile(path); err != nil || string(got) != source {
				t.Error("report changed")
			}
		})
	}
}

func TestArtifactImageWarnings(t *testing.T) {
	var warnings strings.Builder
	_, err := imageEdits([]byte("![](missing.png) ![](https://example.org/remote.png) `![](example.png)`"), nil, &warnings)
	if err != nil || !strings.Contains(warnings.String(), "--attach") || !strings.Contains(warnings.String(), "missing.png") || strings.Contains(warnings.String(), "remote") || strings.Contains(warnings.String(), "example") {
		t.Fatalf("%v %q", err, warnings.String())
	}
}

func TestArtifactSymlinkEscape(t *testing.T) {
	mux := apiServer(t)
	getRPC(t, mux, fixture("tip"), "feature")
	path := bodyFile(t, "![](escape.png)")
	if err := os.Symlink(bodyFile(t, "private"), filepath.Join(filepath.Dir(path), "escape.png")); err != nil {
		t.Fatal(err)
	}
	_, err := execute(t, "artifact", "publish", "feature", "--name", "checkout", "--body-file", path, "--attach", "escape.png")
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("expected rooted file error, got %v", err)
	}
}

func TestArtifactLiteralPercent(t *testing.T) {
	edits, err := imageEdits([]byte("![](100%.png) ![](100%%20done.png)"), map[string]int{"100%.png": 0, "100% done.png": 1}, io.Discard)
	if err != nil || len(edits) != 2 || edits[0].index != 0 || edits[1].index != 1 {
		t.Fatalf("edits %v, error %v", edits, err)
	}
}
