package cargo

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envSliceToMap(env []string) map[string]string {
	result := make(map[string]string, len(env))
	for _, entry := range env {
		key, val, ok := strings.Cut(entry, "=")
		if ok {
			result[key] = val
		}
	}
	return result
}

func TestBuildServerEnv(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin:/bin",
		"HOME=/home/user",
		"SCCACHE_DIR=/tmp/sccache",
		"SCCACHE_CACHE_SIZE=20G",
		"SCCACHE_LOG=info",
		"SCCACHE_ERROR_LOG=/tmp/sccache.log",
		"SCCACHE_IDLE_TIMEOUT=600",
		"SCCACHE_DIRECT=true",
		"SCCACHE_BASEDIRS=/workspace",
		"SCCACHE_LOCAL_RW_MODE=READ_ONLY",
		"SCCACHE_NO_DAEMON=1",
		"SCCACHE_SERVER_UDS=/tmp/old.sock",
		"SCCACHE_SERVER_PORT=4226",
		"SCCACHE_BUCKET=old-s3-bucket",
		"SCCACHE_REGION=us-east-1",
		"SCCACHE_ENDPOINT=https://s3.example.com",
		"SCCACHE_S3_KEY_PREFIX=prefix",
		"SCCACHE_S3_NO_CREDENTIALS=true",
		"SCCACHE_REDIS=redis://localhost",
		"SCCACHE_REDIS_ENDPOINT=redis://localhost:6379",
		"SCCACHE_REDIS_PASSWORD=secret",
		"SCCACHE_MEMCACHED=tcp://localhost:11211",
		"SCCACHE_MEMCACHED_ENDPOINT=tcp://localhost:11211",
		"SCCACHE_GCS_BUCKET=old-gcs-bucket",
		"SCCACHE_GCS_FALLBACK_BUCKET=fallback-gcs-bucket",
		"SCCACHE_GHA_ENABLED=true",
		"SCCACHE_GHA_VERSION=v2",
		"SCCACHE_AZURE_BLOB_CONTAINER=container",
		"SCCACHE_AZURE_CONNECTION_STRING=conn",
		"SCCACHE_WEBDAV_ENDPOINT=https://old-webdav.example.com",
		"SCCACHE_WEBDAV_USERNAME=old-user",
		"SCCACHE_WEBDAV_PASSWORD=old-pass",
		"SCCACHE_WEBDAV_TOKEN=old-token",
		"SCCACHE_WEBDAV_KEY_PREFIX=old-prefix",
		"SCCACHE_OSS_BUCKET=old-oss-bucket",
		"SCCACHE_COS_BUCKET=old-cos-bucket",
		"SCCACHE_MULTILEVEL_CHAIN=s3,disk",
		"SCCACHE_CONF=/tmp/custom-sccache.toml",
		"sccache_bucket=lowercase-bucket",
	}

	removedKeys := []string{
		"SCCACHE_NO_DAEMON",
		"SCCACHE_BUCKET",
		"SCCACHE_REGION",
		"SCCACHE_ENDPOINT",
		"SCCACHE_S3_KEY_PREFIX",
		"SCCACHE_S3_NO_CREDENTIALS",
		"SCCACHE_REDIS",
		"SCCACHE_REDIS_ENDPOINT",
		"SCCACHE_REDIS_PASSWORD",
		"SCCACHE_MEMCACHED",
		"SCCACHE_MEMCACHED_ENDPOINT",
		"SCCACHE_GCS_BUCKET",
		"SCCACHE_GCS_FALLBACK_BUCKET",
		"SCCACHE_GHA_ENABLED",
		"SCCACHE_GHA_VERSION",
		"SCCACHE_AZURE_BLOB_CONTAINER",
		"SCCACHE_AZURE_CONNECTION_STRING",
		"SCCACHE_WEBDAV_KEY_PREFIX",
		"SCCACHE_OSS_BUCKET",
		"SCCACHE_COS_BUCKET",
		"SCCACHE_MULTILEVEL_CHAIN",
		"SCCACHE_CONF",
		"sccache_bucket",
	}

	keptEntries := map[string]string{
		"PATH":                  "/usr/bin:/bin",
		"HOME":                  "/home/user",
		"SCCACHE_DIR":           "/tmp/sccache",
		"SCCACHE_CACHE_SIZE":    "20G",
		"SCCACHE_LOG":           "info",
		"SCCACHE_ERROR_LOG":     "/tmp/sccache.log",
		"SCCACHE_IDLE_TIMEOUT":  "600",
		"SCCACHE_DIRECT":        "true",
		"SCCACHE_BASEDIRS":      "/workspace",
		"SCCACHE_LOCAL_RW_MODE": "READ_ONLY",
	}

	tests := []struct {
		name       string
		addr       sccacheAddress
		cacheHost  string
		orgID      string
		token      string
		wantAdded  map[string]string
		wantAbsent []string
	}{
		{
			name: "uds with org credentials",
			addr: sccacheAddress{
				envKey: "SCCACHE_SERVER_UDS",
				envVal: "/tmp/depot-sccache-123/sccache.sock",
			},
			cacheHost: "https://cache.depot.dev",
			orgID:     "org-abc",
			token:     "depot-secret-token",
			wantAdded: map[string]string{
				"SCCACHE_SERVER_UDS":      "/tmp/depot-sccache-123/sccache.sock",
				"SCCACHE_WEBDAV_ENDPOINT": "https://cache.depot.dev",
				"SCCACHE_WEBDAV_USERNAME": "org-abc",
				"SCCACHE_WEBDAV_PASSWORD": "depot-secret-token",
			},
			wantAbsent: []string{
				"SCCACHE_SERVER_PORT",
				"SCCACHE_WEBDAV_TOKEN",
			},
		},
		{
			name: "tcp port with token-only credentials",
			addr: sccacheAddress{
				envKey: "SCCACHE_SERVER_PORT",
				envVal: "54321",
			},
			cacheHost: "https://cache.depot.dev",
			orgID:     "",
			token:     "depot-secret-token",
			wantAdded: map[string]string{
				"SCCACHE_SERVER_PORT":     "54321",
				"SCCACHE_WEBDAV_ENDPOINT": "https://cache.depot.dev",
				"SCCACHE_WEBDAV_TOKEN":    "depot-secret-token",
			},
			wantAbsent: []string{
				"SCCACHE_SERVER_UDS",
				"SCCACHE_WEBDAV_USERNAME",
				"SCCACHE_WEBDAV_PASSWORD",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildServerEnv(baseEnv, tt.addr, tt.cacheHost, tt.orgID, tt.token)
			gotMap := envSliceToMap(got)

			for k, v := range keptEntries {
				assert.Equal(t, v, gotMap[k], "expected %s to be kept", k)
			}
			for k, v := range tt.wantAdded {
				assert.Equal(t, v, gotMap[k], "expected %s to be set", k)
			}
			for _, k := range removedKeys {
				_, exists := gotMap[k]
				assert.False(t, exists, "expected %s to be removed", k)
			}
			for _, k := range tt.wantAbsent {
				_, exists := gotMap[k]
				assert.False(t, exists, "expected %s to be absent", k)
			}
		})
	}
}

func TestBuildCargoEnv(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin:/bin",
		"RUSTC_WRAPPER=/old/wrapper",
		"SCCACHE_DIR=/tmp/sccache",
		"SCCACHE_CACHE_SIZE=20G",
		"SCCACHE_LOG=debug",
		"SCCACHE_ERROR_LOG=/tmp/sccache.log",
		"SCCACHE_IDLE_TIMEOUT=600",
		"SCCACHE_DIRECT=true",
		"SCCACHE_SERVER_UDS=/tmp/old.sock",
		"SCCACHE_SERVER_PORT=4226",
		"SCCACHE_BUCKET=old-s3-bucket",
		"SCCACHE_REDIS=redis://localhost",
		"SCCACHE_MEMCACHED=tcp://localhost:11211",
		"SCCACHE_GCS_BUCKET=old-gcs-bucket",
		"SCCACHE_GHA_ENABLED=true",
		"SCCACHE_AZURE_BLOB_CONTAINER=container",
		"SCCACHE_WEBDAV_ENDPOINT=https://old-webdav.example.com",
		"SCCACHE_WEBDAV_USERNAME=old-user",
		"SCCACHE_WEBDAV_PASSWORD=old-pass",
		"SCCACHE_WEBDAV_TOKEN=old-token",
		"SCCACHE_OSS_BUCKET=old-oss-bucket",
		"SCCACHE_COS_BUCKET=old-cos-bucket",
		"SCCACHE_MULTILEVEL_CHAIN=s3,disk",
		"SCCACHE_CONF=/tmp/custom-sccache.toml",
	}

	tests := []struct {
		name       string
		addr       sccacheAddress
		wantAdded  map[string]string
		wantAbsent []string
	}{
		{
			name: "uds address",
			addr: sccacheAddress{
				envKey: "SCCACHE_SERVER_UDS",
				envVal: "/tmp/depot-sccache-123/sccache.sock",
			},
			wantAdded: map[string]string{
				"RUSTC_WRAPPER":      "/opt/homebrew/bin/sccache",
				"SCCACHE_SERVER_UDS": "/tmp/depot-sccache-123/sccache.sock",
			},
			wantAbsent: []string{"SCCACHE_SERVER_PORT"},
		},
		{
			name: "tcp port address",
			addr: sccacheAddress{
				envKey: "SCCACHE_SERVER_PORT",
				envVal: "54321",
			},
			wantAdded: map[string]string{
				"RUSTC_WRAPPER":       "/opt/homebrew/bin/sccache",
				"SCCACHE_SERVER_PORT": "54321",
			},
			wantAbsent: []string{"SCCACHE_SERVER_UDS"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := buildCargoEnv(baseEnv, tt.addr, "/opt/homebrew/bin/sccache")
			gotMap := envSliceToMap(got)

			assert.Equal(t, "/usr/bin:/bin", gotMap["PATH"])
			assert.Equal(t, "/tmp/sccache", gotMap["SCCACHE_DIR"])
			assert.Equal(t, "20G", gotMap["SCCACHE_CACHE_SIZE"])
			assert.Equal(t, "debug", gotMap["SCCACHE_LOG"])
			assert.Equal(t, "/tmp/sccache.log", gotMap["SCCACHE_ERROR_LOG"])
			assert.Equal(t, "600", gotMap["SCCACHE_IDLE_TIMEOUT"])
			assert.Equal(t, "true", gotMap["SCCACHE_DIRECT"])

			for k, v := range tt.wantAdded {
				assert.Equal(t, v, gotMap[k], "expected %s to be set", k)
			}
			for _, k := range tt.wantAbsent {
				_, exists := gotMap[k]
				assert.False(t, exists, "expected %s to be absent", k)
			}

			for k := range gotMap {
				assert.False(t, strings.HasPrefix(strings.ToUpper(k), "SCCACHE_WEBDAV_"), "cargo env must not contain %s", k)
				assert.False(t, isSccacheBackendEnvVar(k), "cargo env must not contain backend var %s", k)
			}

			wrapperCount := 0
			for _, entry := range got {
				if strings.HasPrefix(entry, "RUSTC_WRAPPER=") {
					wrapperCount++
				}
			}
			assert.Equal(t, 1, wrapperCount, "expected exactly one RUSTC_WRAPPER entry")
		})
	}
}

func TestBuildStopServerEnv(t *testing.T) {
	baseEnv := []string{
		"PATH=/usr/bin:/bin",
		"SCCACHE_SERVER_UDS=/tmp/old.sock",
		"SCCACHE_SERVER_PORT=4226",
		"SCCACHE_WEBDAV_TOKEN=old-token",
	}
	addr := sccacheAddress{
		envKey: "SCCACHE_SERVER_UDS",
		envVal: "/tmp/depot-sccache-123/sccache.sock",
	}

	got := envSliceToMap(buildStopServerEnv(baseEnv, addr))
	assert.Equal(t, "/usr/bin:/bin", got["PATH"])
	assert.Equal(t, "/tmp/depot-sccache-123/sccache.sock", got["SCCACHE_SERVER_UDS"])
	_, hasPort := got["SCCACHE_SERVER_PORT"]
	assert.False(t, hasPort)
	_, hasToken := got["SCCACHE_WEBDAV_TOKEN"]
	assert.False(t, hasToken)
}

func TestSupportsServerUDS(t *testing.T) {
	tests := []struct {
		name          string
		goos          string
		versionOutput string
		want          bool
	}{
		{name: "macos 0.21.0", goos: "darwin", versionOutput: "sccache 0.21.0\n", want: true},
		{name: "linux 0.9.0", goos: "linux", versionOutput: "sccache 0.9.0", want: true},
		{name: "linux 0.9.0-pre.1", goos: "linux", versionOutput: "sccache 0.9.0-pre.1", want: true},
		{name: "linux 1.0.0", goos: "linux", versionOutput: "sccache 1.0.0", want: true},
		{name: "macos 0.8.2", goos: "darwin", versionOutput: "sccache 0.8.2\n", want: false},
		{name: "linux 0.7.7", goos: "linux", versionOutput: "sccache 0.7.7", want: false},
		{name: "windows 0.21.0", goos: "windows", versionOutput: "sccache 0.21.0\n", want: false},
		{name: "empty output", goos: "linux", versionOutput: "", want: false},
		{name: "malformed output", goos: "linux", versionOutput: "sccache unknown", want: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, supportsServerUDS(tt.goos, tt.versionOutput))
		})
	}
}

func TestAllocateFreePort(t *testing.T) {
	port, err := allocateFreePort()
	require.NoError(t, err)

	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err, "allocated port must be released and immediately bindable")
	_ = listener.Close()
}

func TestRunServerKeepalive(t *testing.T) {
	tempDir := t.TempDir()
	logPath := filepath.Join(tempDir, "pings.log")
	srcPath := filepath.Join(tempDir, "main.go")
	binPath := filepath.Join(tempDir, "fake-sccache")
	if runtime.GOOS == "windows" {
		binPath += ".exe"
	}

	fakeSccacheSrc := `package main
import (
	"fmt"
	"os"
	"strings"
)
func main() {
	f, err := os.OpenFile(os.Getenv("KEEPALIVE_LOG"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		os.Exit(1)
	}
	defer f.Close()
	_, _ = fmt.Fprintf(f, "%s|%s|%s\n",
		strings.Join(os.Args[1:], " "),
		os.Getenv("SCCACHE_SERVER_UDS"),
		os.Getenv("SCCACHE_WEBDAV_PASSWORD"),
	)
}
`
	require.NoError(t, os.WriteFile(srcPath, []byte(fakeSccacheSrc), 0o600))
	buildCmd := exec.Command("go", "build", "-o", binPath, srcPath)
	out, err := buildCmd.CombinedOutput()
	require.NoError(t, err, "failed to build fake sccache: %s", string(out))

	addr := sccacheAddress{
		envKey: "SCCACHE_SERVER_UDS",
		envVal: "/tmp/depot-sccache-test/sccache.sock",
	}
	baseEnv := []string{
		"KEEPALIVE_LOG=" + logPath,
		"SCCACHE_WEBDAV_PASSWORD=secret-token",
	}
	env := buildStopServerEnv(baseEnv, addr)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		runServerKeepalive(ctx, binPath, env, 30*time.Millisecond)
	}()

	require.Eventually(t, func() bool {
		data, err := os.ReadFile(logPath)
		if err != nil {
			return false
		}
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		return len(lines) >= 2
	}, 5*time.Second, 20*time.Millisecond, "expected keepalive to ping the dedicated server repeatedly")

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runServerKeepalive did not stop after context cancellation")
	}

	data, err := os.ReadFile(logPath)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	require.GreaterOrEqual(t, len(lines), 2)
	for _, line := range lines {
		assert.Equal(t, "--show-stats|/tmp/depot-sccache-test/sccache.sock|", line)
	}
}
