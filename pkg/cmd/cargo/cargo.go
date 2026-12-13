package cargo

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/depot/cli/pkg/cmd/gocache"
	"github.com/depot/cli/pkg/config"
	"github.com/depot/cli/pkg/helpers"
	"github.com/depot/cli/pkg/runtoken"
	"github.com/spf13/cobra"
)

const (
	// macOS limits sockaddr_un.sun_path to 104 bytes including the NUL terminator.
	maxUnixSocketPathLen    = 104
	defaultSccacheIdleSecs  = 600
	stopServerTimeout       = 5 * time.Second
	keepaliveRequestTimeout = 5 * time.Second
)

var (
	orgID string

	sccacheBackendExactVars = map[string]struct{}{
		"SCCACHE_BUCKET":    {},
		"SCCACHE_REGION":    {},
		"SCCACHE_ENDPOINT":  {},
		"SCCACHE_REDIS":     {},
		"SCCACHE_MEMCACHED": {},
		"SCCACHE_CONF":      {},
	}

	sccacheBackendPrefixes = []string{
		"SCCACHE_S3_",
		"SCCACHE_REDIS_",
		"SCCACHE_MEMCACHED_",
		"SCCACHE_GCS_",
		"SCCACHE_GHA_",
		"SCCACHE_AZURE_",
		"SCCACHE_WEBDAV_",
		"SCCACHE_OSS_",
		"SCCACHE_COS_",
		"SCCACHE_MULTILEVEL_",
	}
)

type sccacheAddress struct {
	envKey  string
	envVal  string
	tempDir string
}

func (a sccacheAddress) envEntry() string {
	return a.envKey + "=" + a.envVal
}

func (a sccacheAddress) cleanup() {
	if a.tempDir != "" {
		_ = os.RemoveAll(a.tempDir)
	}
}

func NewCmdCargo() *cobra.Command {
	cmd := &cobra.Command{
		Use:                "cargo [cargo-flags]...",
		Short:              "Run cargo with Depot caching",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()

			var cargoArgs []string
			i := 0
			for i < len(args) {
				arg := args[i]
				if arg == "--org" && i+1 < len(args) {
					orgID = args[i+1]
					i += 2
				} else if after, ok := strings.CutPrefix(arg, "--org="); ok {
					orgID = after
					i++
				} else {
					cargoArgs = append(cargoArgs, arg)
					i++
				}
			}

			if orgID == "" {
				orgID = config.GetCurrentOrganization()
			}

			sccachePath, err := exec.LookPath("sccache")
			if err != nil {
				return fmt.Errorf("sccache not found in PATH: %w\n\nPlease install sccache: cargo install sccache", err)
			}

			token, err := helpers.ResolveCacheAuth(ctx, "")
			if err != nil {
				return fmt.Errorf("failed to resolve token: %w", err)
			}
			// sccache keeps the token for the whole build, and a managed run's own expires in minutes.
			if source := runtoken.Default(); source != nil && source.Minted(token) {
				return fmt.Errorf("depot cargo needs a long-lived token: pass DEPOT_TOKEN or DEPOT_CACHE_TOKEN")
			}

			cacheHost := os.Getenv("DEPOT_CACHE_HOST")
			if cacheHost == "" {
				cacheHost = gocache.DefaultCacheHost
			}

			addr, err := allocateServerAddress(ctx, sccachePath)
			if err != nil {
				return err
			}

			baseEnv := os.Environ()
			startCmd := exec.CommandContext(ctx, sccachePath, "--start-server")
			startCmd.Env = buildServerEnv(baseEnv, addr, cacheHost, orgID, token)
			if out, err := startCmd.CombinedOutput(); err != nil {
				addr.cleanup()
				return fmt.Errorf("failed to start sccache server: %w\n%s", err, strings.TrimSpace(string(out)))
			}

			stopServer := func() {
				stopCtx, cancel := context.WithTimeout(context.Background(), stopServerTimeout)
				defer cancel()
				stopCmd := exec.CommandContext(stopCtx, sccachePath, "--stop-server")
				stopCmd.Env = buildStopServerEnv(baseEnv, addr)
				_ = stopCmd.Run()
				addr.cleanup()
			}

			cargoCmd := exec.CommandContext(ctx, "cargo", cargoArgs...)
			cargoCmd.Stdin = os.Stdin
			cargoCmd.Stdout = os.Stdout
			cargoCmd.Stderr = os.Stderr
			cargoCmd.Env = buildCargoEnv(baseEnv, addr, sccachePath)

			signalCh := make(chan os.Signal, 1)
			var forwardedSignals []os.Signal
			for _, sig := range []os.Signal{syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP} {
				if !signal.Ignored(sig) {
					forwardedSignals = append(forwardedSignals, sig)
				}
			}
			if len(forwardedSignals) > 0 {
				signal.Notify(signalCh, forwardedSignals...)
			}

			if err := cargoCmd.Start(); err != nil {
				signal.Stop(signalCh)
				stopServer()
				return err
			}

			keepaliveCtx, cancelKeepalive := context.WithCancel(context.Background())
			var keepaliveWG sync.WaitGroup
			if interval := serverKeepaliveInterval(baseEnv); interval > 0 {
				keepaliveEnv := buildStopServerEnv(baseEnv, addr)
				keepaliveWG.Add(1)
				go func() {
					defer keepaliveWG.Done()
					runServerKeepalive(keepaliveCtx, sccachePath, keepaliveEnv, interval)
				}()
			}

			doneCh := make(chan struct{})
			go func() {
				for {
					select {
					case sig := <-signalCh:
						_ = cargoCmd.Process.Signal(sig)
					case <-doneCh:
						return
					}
				}
			}()

			err = cargoCmd.Wait()
			signal.Stop(signalCh)
			close(doneCh)
			cancelKeepalive()
			keepaliveWG.Wait()
			stopServer()

			if err != nil {
				if exitErr, ok := err.(*exec.ExitError); ok {
					os.Exit(exitErr.ExitCode())
				}
				return err
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&orgID, "org", "", "Organization ID")
	cmd.Flags().Lookup("org").Hidden = true

	return cmd
}

func allocateServerAddress(ctx context.Context, sccachePath string) (sccacheAddress, error) {
	if runtime.GOOS != "windows" {
		if out, err := exec.CommandContext(ctx, sccachePath, "--version").Output(); err == nil && supportsServerUDS(runtime.GOOS, string(out)) {
			if tempDir, err := os.MkdirTemp("", "depot-sccache-*"); err == nil {
				socketPath := filepath.Join(tempDir, "sccache.sock")
				if len(socketPath) < maxUnixSocketPathLen {
					return sccacheAddress{
						envKey:  "SCCACHE_SERVER_UDS",
						envVal:  socketPath,
						tempDir: tempDir,
					}, nil
				}
				_ = os.RemoveAll(tempDir)
			}
		}
	}

	port, err := allocateFreePort()
	if err != nil {
		return sccacheAddress{}, fmt.Errorf("failed to allocate sccache server port: %w", err)
	}

	return sccacheAddress{
		envKey: "SCCACHE_SERVER_PORT",
		envVal: strconv.Itoa(port),
	}, nil
}

func allocateFreePort() (int, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()
	return listener.Addr().(*net.TCPAddr).Port, nil
}

// sccache added Unix domain socket support in 0.9.0 on Unix platforms only.
func supportsServerUDS(goos string, versionOutput string) bool {
	if goos == "windows" {
		return false
	}
	fields := strings.Fields(versionOutput)
	if len(fields) < 2 {
		return false
	}
	version := strings.TrimPrefix(fields[1], "v")
	parts := strings.SplitN(version, ".", 3)
	if len(parts) < 2 {
		return false
	}
	major, err := strconv.Atoi(parts[0])
	if err != nil {
		return false
	}
	minorStr, _, _ := strings.Cut(parts[1], "-")
	minor, err := strconv.Atoi(minorStr)
	if err != nil {
		return false
	}
	return major > 0 || (major == 0 && minor >= 9)
}

func isSccacheBackendEnvVar(key string) bool {
	upper := strings.ToUpper(key)
	if _, ok := sccacheBackendExactVars[upper]; ok {
		return true
	}
	for _, prefix := range sccacheBackendPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	return false
}

func isSccacheServerAddressEnvVar(key string) bool {
	upper := strings.ToUpper(key)
	return upper == "SCCACHE_SERVER_UDS" || upper == "SCCACHE_SERVER_PORT"
}

func buildServerEnv(baseEnv []string, addr sccacheAddress, cacheHost, orgID, token string) []string {
	env := make([]string, 0, len(baseEnv)+4)
	for _, entry := range baseEnv {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if isSccacheBackendEnvVar(key) ||
			isSccacheServerAddressEnvVar(key) ||
			strings.EqualFold(key, "SCCACHE_NO_DAEMON") {
			continue
		}
		env = append(env, entry)
	}

	env = append(env, addr.envEntry())
	env = append(env, fmt.Sprintf("SCCACHE_WEBDAV_ENDPOINT=%s", cacheHost))
	if orgID != "" {
		env = append(env, fmt.Sprintf("SCCACHE_WEBDAV_USERNAME=%s", orgID))
		env = append(env, fmt.Sprintf("SCCACHE_WEBDAV_PASSWORD=%s", token))
	} else {
		env = append(env, fmt.Sprintf("SCCACHE_WEBDAV_TOKEN=%s", token))
	}
	return env
}

func buildCargoEnv(baseEnv []string, addr sccacheAddress, sccachePath string) []string {
	env := make([]string, 0, len(baseEnv)+2)
	for _, entry := range baseEnv {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if isSccacheBackendEnvVar(key) || isSccacheServerAddressEnvVar(key) || strings.EqualFold(key, "RUSTC_WRAPPER") {
			continue
		}
		env = append(env, entry)
	}

	env = append(env, fmt.Sprintf("RUSTC_WRAPPER=%s", sccachePath))
	env = append(env, addr.envEntry())
	return env
}

func buildStopServerEnv(baseEnv []string, addr sccacheAddress) []string {
	env := make([]string, 0, len(baseEnv)+1)
	for _, entry := range baseEnv {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if isSccacheBackendEnvVar(key) || isSccacheServerAddressEnvVar(key) {
			continue
		}
		env = append(env, entry)
	}

	env = append(env, addr.envEntry())
	return env
}

func serverKeepaliveInterval(baseEnv []string) time.Duration {
	idleSecs := defaultSccacheIdleSecs
	for _, entry := range baseEnv {
		key, val, ok := strings.Cut(entry, "=")
		if !ok || !strings.EqualFold(key, "SCCACHE_IDLE_TIMEOUT") {
			continue
		}
		parsed, err := strconv.Atoi(val)
		if err != nil || parsed < 0 {
			idleSecs = defaultSccacheIdleSecs
			continue
		}
		idleSecs = parsed
	}
	if idleSecs == 0 {
		return 0
	}
	return time.Duration(idleSecs) * time.Second / 2
}

// Keep the dedicated server from idling out mid-build while preserving a finite
// idle timeout if depot exits abnormally without running stopServer.
func runServerKeepalive(ctx context.Context, sccachePath string, env []string, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reqCtx, cancel := context.WithTimeout(ctx, keepaliveRequestTimeout)
			cmd := exec.CommandContext(reqCtx, sccachePath, "--show-stats")
			cmd.Env = env
			_ = cmd.Run()
			cancel()
		}
	}
}
