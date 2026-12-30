package load

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/depot/cli/internal/build"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	docker "github.com/moby/moby/client"
)

var proxyImage = "public.ecr.aws/depot/cli:" + build.Version //

var proxyPort = network.MustParsePort("8888/tcp")

type ProxyContainer struct {
	ID   string
	Port string
}

type ProxyConfig struct {
	// Addr is the remote buildkit address (e.g. tcp://192.168.0.1)
	Addr       string
	ServerName string
	CACert     []byte
	Key        []byte
	Cert       []byte

	// RawManifest is the raw manifest bytes for the single image to serve.
	RawManifest []byte
	// RawConfig is the raw config bytes for the single image to serve.
	RawConfig []byte
}

// maxEnvSize is the size at which Linux refuses to start a process because one
// environment variable is too long (MAX_ARG_STRLEN, which counts the final NUL).
const maxEnvSize = 128 * 1024

// imageEnv returns the environment variables that hold the manifest and config.
// A value that is too long for the environment is returned as a file instead,
// and its variable holds the path.
func (c *ProxyConfig) imageEnv() (env []string, files map[string][]byte) {
	files = map[string][]byte{}
	add := func(name, path string, data []byte) {
		value := name + "=" + base64.StdEncoding.EncodeToString(data)
		if len(value) >= maxEnvSize {
			files[path] = data
			value = name + "_FILE=/" + path
		}
		env = append(env, value)
	}
	add("MANIFEST", "depot-manifest.json", c.RawManifest)
	add("CONFIG", "depot-config.json", c.RawConfig)
	return env, files
}

// Runs a proxy container via the docker API so that the docker daemon can pull from the local depot registry.
// This is specifically to handle docker for desktop running in a VM restricting access to the host network.
// The proxy image runs a registry proxy that connects to the remote depot buildkitd instance.
func RunProxyImage(ctx context.Context, dockerapi docker.APIClient, config *ProxyConfig) (*ProxyContainer, error) {
	if err := PullProxyImage(ctx, dockerapi, proxyImage); err != nil {
		return nil, err
	}

	imageEnv, files := config.imageEnv()

	resp, err := dockerapi.ContainerCreate(ctx, docker.ContainerCreateOptions{
		Config: &container.Config{
			Image: proxyImage,
			ExposedPorts: network.PortSet{
				proxyPort: struct{}{},
			},
			Env: append([]string{
				fmt.Sprintf("CA_CERT=%s", base64.StdEncoding.EncodeToString(config.CACert)),
				fmt.Sprintf("KEY=%s", base64.StdEncoding.EncodeToString(config.Key)),
				fmt.Sprintf("CERT=%s", base64.StdEncoding.EncodeToString(config.Cert)),
				fmt.Sprintf("ADDR=%s", base64.StdEncoding.EncodeToString([]byte(config.Addr))),
				fmt.Sprintf("SERVER_NAME=%s", base64.StdEncoding.EncodeToString([]byte(config.ServerName))),
			}, imageEnv...),
			Cmd: []string{"buildkit-registry-proxy"},
			Healthcheck: &container.HealthConfig{
				Test:        []string{"CMD", "curl", "-f", "http://localhost:8888/v2"},
				Timeout:     time.Second,
				Interval:    time.Second,
				StartPeriod: 0,
				Retries:     10,
			},
		},
		HostConfig: &container.HostConfig{
			PublishAllPorts: true,
			// This is the trick to make sure that the proxy container can
			// access the host network in a cross platform way.
			ExtraHosts: []string{"host.docker.internal:host-gateway"},
		},
		Name: fmt.Sprintf("depot-registry-proxy-%s", RandImageName()), // unique container name
	})

	if err != nil {
		return nil, err
	}

	if len(files) > 0 {
		if err := copyFiles(ctx, dockerapi, resp.ID, files); err != nil {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_ = StopProxyContainer(ctx, dockerapi, resp.ID)
			return nil, fmt.Errorf("unable to copy the image config to the registry proxy: %w", err)
		}
	}

	if _, err := dockerapi.ContainerStart(ctx, resp.ID, docker.ContainerStartOptions{}); err != nil {
		return nil, err
	}

	notReady := errors.New("timed out waiting for registry to be ready")
	for retries := 0; retries < 10; retries++ {
		result, err := dockerapi.ContainerInspect(ctx, resp.ID, docker.ContainerInspectOptions{})
		if err != nil {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_ = StopProxyContainer(ctx, dockerapi, resp.ID)
			return nil, err
		}

		inspect := result.Container
		if inspect.State.Health != nil && inspect.State.Health.Status == container.Healthy {
			binds := inspect.NetworkSettings.Ports[proxyPort]
			var proxyPortOnHost string
			for _, bind := range binds {
				proxyPortOnHost = bind.HostPort
			}

			return &ProxyContainer{
				ID:   resp.ID,
				Port: proxyPortOnHost,
			}, nil
		}

		// The proxy runs until the CLI removes it, so once it exits it cannot become ready.
		if inspect.State.Status == container.StateExited || inspect.State.Status == container.StateDead {
			notReady = fmt.Errorf("registry proxy exited with code %d", inspect.State.ExitCode)
			break
		}

		time.Sleep(1 * time.Second)
	}

	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if line := lastProxyLog(ctx, dockerapi, resp.ID); line != "" {
		notReady = fmt.Errorf("%w: %s", notReady, line)
	}
	_ = StopProxyContainer(ctx, dockerapi, resp.ID)
	return nil, notReady
}

// copyFiles writes files to the root directory of a container.
func copyFiles(ctx context.Context, dockerapi docker.APIClient, containerID string, files map[string][]byte) error {
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for name, data := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o444, Size: int64(len(data))}); err != nil {
			return err
		}
		if _, err := tw.Write(data); err != nil {
			return err
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	_, err := dockerapi.CopyToContainer(ctx, containerID, docker.CopyToContainerOptions{DestinationPath: "/", Content: &archive})
	return err
}

// lastProxyLog returns the last line that the proxy logged, or an empty string
// when there is none or it cannot be read.
func lastProxyLog(ctx context.Context, dockerapi docker.APIClient, containerID string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	logs, err := dockerapi.ContainerLogs(ctx, containerID, docker.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Tail: "1"})
	if err != nil {
		return ""
	}
	defer func() { _ = logs.Close() }()

	var out bytes.Buffer
	_, _ = stdcopy.StdCopy(&out, &out, io.LimitReader(logs, 64*1024))
	return strings.TrimSpace(out.String())
}

var (
	downloadedProxyImage  sync.Once
	downloadProxyImageErr error
)

// PullProxyImage will pull the proxy image into docker.
// This is done once per process as a performance optimization.
// Additionally, if the proxy image is already present, this will not pull the image.
func PullProxyImage(ctx context.Context, dockerapi docker.APIClient, imageName string) error {
	downloadedProxyImage.Do(func() {
		// Check if image already has been downloaded.
		images, err := dockerapi.ImageList(ctx, docker.ImageListOptions{
			Filters: make(docker.Filters).Add("reference", imageName),
		})

		// Any error or no matching images means we need to pull the image.
		// The goal is to save about a second or two of startup time.
		if err != nil || len(images.Items) == 0 {
			var body io.ReadCloser
			body, downloadProxyImageErr = dockerapi.ImagePull(ctx, imageName, docker.ImagePullOptions{})
			if downloadProxyImageErr != nil {
				return
			}
			defer func() { _ = body.Close() }()
			_, downloadProxyImageErr = io.Copy(io.Discard, body)
			return
		}
	})

	return downloadProxyImageErr
}

// Forcefully stops and removes the proxy container.
func StopProxyContainer(ctx context.Context, dockerapi docker.APIClient, containerID string) error {
	_, err := dockerapi.ContainerRemove(ctx, containerID, docker.ContainerRemoveOptions{Force: true, RemoveVolumes: true})
	return err
}
