package gocache

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeRemote struct {
	*httptest.Server

	mu        sync.Mutex
	entries   map[string][]byte
	uploads   int
	putStatus int
}

func newFakeRemote(t *testing.T) *fakeRemote {
	t.Helper()
	remote := &fakeRemote{entries: map[string][]byte{}, putStatus: http.StatusCreated}
	remote.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		remote.mu.Lock()
		defer remote.mu.Unlock()
		if r.Method == http.MethodPut {
			remote.uploads++
			if remote.putStatus == http.StatusCreated {
				remote.entries[r.URL.Path] = body
			}
			w.WriteHeader(remote.putStatus)
			return
		}
		entry, ok := remote.entries[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(entry)
	}))
	t.Cleanup(remote.Close)
	return remote
}

func (r *fakeRemote) setPutStatus(status int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.putStatus = status
}

func (r *fakeRemote) assertUploads(t *testing.T, want int) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.uploads != want {
		t.Fatalf("remote received %d uploads, want %d", r.uploads, want)
	}
}

func putRemote(t *testing.T, disk *DiskCache, baseURL, orgID, actionID string, content []byte) {
	t.Helper()
	cache := NewCache(baseURL, orgID, "token", disk.Dir, false).RemoteCache
	_, err := cache.Put(context.Background(), actionID, outputIDOf(content), int64(len(content)), bytes.NewReader(content))
	if err != nil {
		t.Fatalf("put %s: %v", actionID, err)
	}
	cache.wg.Wait()
	cache.CtxCancel()
}

func TestRemoteCachePutSkipsRecordedEntry(t *testing.T) {
	for _, content := range [][]byte{[]byte("compiled package"), {}} {
		remote := newFakeRemote(t)
		disk := newTestDiskCache(t)
		putRemote(t, disk, remote.URL, "org", actionIDOf("a"), content)
		putRemote(t, disk, remote.URL, "org", actionIDOf("a"), content)
		remote.assertUploads(t, 1)
	}
}

func TestRemoteCachePutSkipsDownloadedEntry(t *testing.T) {
	remote := newFakeRemote(t)
	content := []byte("compiled package")
	putRemote(t, newTestDiskCache(t), remote.URL, "org", actionIDOf("a"), content)

	disk := newTestDiskCache(t)
	cache := NewCache(remote.URL, "org", "token", disk.Dir, false).RemoteCache
	defer cache.CtxCancel()
	if outputID, _, err := cache.Get(context.Background(), actionIDOf("a")); err != nil || outputID != outputIDOf(content) {
		t.Fatalf("get: outputID = %q, err = %v", outputID, err)
	}

	putRemote(t, disk, remote.URL, "org", actionIDOf("a"), content)
	remote.assertUploads(t, 1)
}

func TestRemoteCachePutRetriesFailedUpload(t *testing.T) {
	remote := newFakeRemote(t)
	disk := newTestDiskCache(t)
	content := []byte("compiled package")

	remote.setPutStatus(http.StatusInternalServerError)
	putRemote(t, disk, remote.URL, "org", actionIDOf("a"), content)
	remote.setPutStatus(http.StatusCreated)
	putRemote(t, disk, remote.URL, "org", actionIDOf("a"), content)
	remote.assertUploads(t, 2)
	putRemote(t, disk, remote.URL, "org", actionIDOf("a"), content)
	remote.assertUploads(t, 2)
}

func TestRemoteCachePutUploadsWhenRecordDoesNotApply(t *testing.T) {
	content := []byte("compiled package")
	tests := map[string]func(t *testing.T, disk *DiskCache, remote *fakeRemote){
		"other output": func(t *testing.T, disk *DiskCache, remote *fakeRemote) {
			putRemote(t, disk, remote.URL, "org", actionIDOf("a"), []byte("other output"))
		},
		"other organization": func(t *testing.T, disk *DiskCache, remote *fakeRemote) {
			putRemote(t, disk, remote.URL, "other", actionIDOf("a"), content)
		},
		"other host": func(t *testing.T, disk *DiskCache, remote *fakeRemote) {
			otherHost := strings.Replace(remote.URL, "127.0.0.1", "localhost", 1)
			putRemote(t, disk, otherHost, "org", actionIDOf("a"), content)
		},
		"old record": func(t *testing.T, disk *DiskCache, remote *fakeRemote) {
			old := time.Now().Add(-remoteRecordLifetime - time.Minute)
			if err := os.Chtimes(fileNameRemoteRecord(disk.Dir, actionIDOf("a")), old, old); err != nil {
				t.Fatal(err)
			}
			putRemote(t, disk, remote.URL, "org", actionIDOf("a"), content)
		},
	}
	for name, putAgain := range tests {
		t.Run(name, func(t *testing.T) {
			remote := newFakeRemote(t)
			disk := newTestDiskCache(t)
			putRemote(t, disk, remote.URL, "org", actionIDOf("a"), content)
			putAgain(t, disk, remote)
			remote.assertUploads(t, 2)
		})
	}
}

func TestDiskCachePutReplacesActionOutput(t *testing.T) {
	dc := newTestDiskCache(t)
	first, second := []byte("first output"), []byte("second output")
	for _, content := range [][]byte{first, second, first} {
		putOutput(t, dc, actionIDOf("a"), content)
		assertCached(t, dc, actionIDOf("a"), content)
	}
}

func TestRemoteCachePutSeparatesTokensWithoutOrganization(t *testing.T) {
	runToken := func(orgID string, expiry int) string {
		claims := fmt.Sprintf(`{"exp":%d,"sub":"spiffe://depot.test/org/%s/sandbox/a"}`, expiry, orgID)
		return "header." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".signature"
	}
	tests := []struct {
		name          string
		first, second string
		wantUploads   int
	}{
		{"same token", "token-a", "token-a", 1},
		{"other token", "token-a", "token-b", 2},
		{"refreshed run token", runToken("a", 1), runToken("a", 2), 1},
		{"run token of other organization", runToken("a", 1), runToken("b", 1), 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			remote := newFakeRemote(t)
			disk := newTestDiskCache(t)
			content := []byte("compiled package")
			for _, token := range []string{tt.first, tt.second} {
				cache := NewCache(remote.URL, "", token, disk.Dir, false).RemoteCache
				if _, err := cache.Put(context.Background(), actionIDOf("a"), outputIDOf(content), int64(len(content)), bytes.NewReader(content)); err != nil {
					t.Fatal(err)
				}
				cache.wg.Wait()
				cache.CtxCancel()

				record, err := os.ReadFile(fileNameRemoteRecord(disk.Dir, actionIDOf("a")))
				if err != nil {
					t.Fatal(err)
				}
				if strings.Contains(string(record), token) {
					t.Fatal("the record contains the token")
				}
			}
			remote.assertUploads(t, tt.wantUploads)
		})
	}
}
