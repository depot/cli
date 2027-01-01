package load

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/image"
	docker "github.com/moby/moby/client"
)

// fakeDocker runs a proxy container that is in the given state from the start.
type fakeDocker struct {
	docker.APIClient
	state container.State
	log   string
	// cancelAt is the call during which cancel runs.
	cancelAt string
	cancel   context.CancelFunc

	env    []string
	copied map[string]string
	calls  []string
}

func (f *fakeDocker) call(ctx context.Context, name string) error {
	if name == f.cancelAt {
		f.cancel()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.calls = append(f.calls, name)
	return nil
}

func (f *fakeDocker) ImageList(context.Context, docker.ImageListOptions) (docker.ImageListResult, error) {
	return docker.ImageListResult{Items: []image.Summary{{}}}, nil
}

func (f *fakeDocker) ContainerCreate(_ context.Context, opts docker.ContainerCreateOptions) (docker.ContainerCreateResult, error) {
	f.calls = append(f.calls, "create")
	f.env = opts.Config.Env
	return docker.ContainerCreateResult{ID: "proxy"}, nil
}

func (f *fakeDocker) CopyToContainer(ctx context.Context, _ string, opts docker.CopyToContainerOptions) (docker.CopyToContainerResult, error) {
	if err := f.call(ctx, "copy"); err != nil {
		return docker.CopyToContainerResult{}, err
	}
	f.copied = map[string]string{}
	tr := tar.NewReader(opts.Content)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return docker.CopyToContainerResult{}, nil
		}
		if err != nil {
			return docker.CopyToContainerResult{}, err
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return docker.CopyToContainerResult{}, err
		}
		f.copied[opts.DestinationPath+header.Name] = string(data)
	}
}

func (f *fakeDocker) ContainerStart(ctx context.Context, _ string, _ docker.ContainerStartOptions) (docker.ContainerStartResult, error) {
	return docker.ContainerStartResult{}, f.call(ctx, "start")
}

func (f *fakeDocker) ContainerInspect(ctx context.Context, _ string, _ docker.ContainerInspectOptions) (docker.ContainerInspectResult, error) {
	if f.cancelAt == "inspect" {
		f.cancel()
	}
	if err := ctx.Err(); err != nil {
		return docker.ContainerInspectResult{}, err
	}
	return docker.ContainerInspectResult{Container: container.InspectResponse{State: &f.state, NetworkSettings: &container.NetworkSettings{}}}, nil
}

func (f *fakeDocker) ContainerLogs(context.Context, string, docker.ContainerLogsOptions) (docker.ContainerLogsResult, error) {
	// Docker prefixes each frame with the stream, three zero bytes, and the length.
	frame := append([]byte{byte(stdcopy.Stderr), 0, 0, 0, 0, 0, 0, byte(len(f.log))}, f.log...)
	return io.NopCloser(bytes.NewReader(frame)), nil
}

func (f *fakeDocker) ContainerRemove(ctx context.Context, _ string, _ docker.ContainerRemoveOptions) (docker.ContainerRemoveResult, error) {
	return docker.ContainerRemoveResult{}, f.call(ctx, "remove")
}

func TestRunProxyImageReportsWhyTheProxyExited(t *testing.T) {
	api := &fakeDocker{state: container.State{Status: container.StateExited, ExitCode: 255}, log: "argument list too long\n"}

	start := time.Now()
	_, err := RunProxyImage(context.Background(), api, &ProxyConfig{})
	if err == nil || err.Error() != "registry proxy exited with code 255: argument list too long" {
		t.Fatalf("RunProxyImage() error = %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("RunProxyImage() took %s to report an exited proxy", elapsed)
	}
	if want := []string{"create", "start", "remove"}; !slices.Equal(api.calls, want) {
		t.Errorf("calls = %v, want %v", api.calls, want)
	}
}

func TestRunProxyImageRemovesTheContainerWhenCanceled(t *testing.T) {
	for _, cancelAt := range []string{"copy", "start", "inspect"} {
		t.Run(cancelAt, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			api := &fakeDocker{state: container.State{Status: container.StateRunning}, cancelAt: cancelAt, cancel: cancel}

			_, err := RunProxyImage(ctx, api, &ProxyConfig{RawConfig: make([]byte, maxEnvSize)})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("RunProxyImage() error = %v, want context.Canceled", err)
			}
			if !slices.Contains(api.calls, "remove") {
				t.Errorf("calls = %v, want the container removed", api.calls)
			}
		})
	}
}

func TestRunProxyImageCopiesConfigTooLongForTheEnvironment(t *testing.T) {
	api := &fakeDocker{state: container.State{Status: container.StateRunning, Health: &container.Health{Status: container.Healthy}}}
	config := strings.Repeat("c", 100_000)

	if _, err := RunProxyImage(context.Background(), api, &ProxyConfig{RawManifest: []byte("{}"), RawConfig: []byte(config)}); err != nil {
		t.Fatal(err)
	}
	if want := []string{"create", "copy", "start"}; !slices.Equal(api.calls, want) {
		t.Errorf("calls = %v, want %v", api.calls, want)
	}
	if len(api.copied) != 1 || api.copied["/depot-config.json"] != config {
		t.Errorf("the config was not copied to /depot-config.json")
	}
	for _, want := range []string{"MANIFEST=e30=", "CONFIG_FILE=/depot-config.json"} {
		if !slices.Contains(api.env, want) {
			t.Errorf("the environment does not contain %s", want)
		}
	}
}

func TestImageEnvStaysUnderTheLinuxLimit(t *testing.T) {
	// 98,298 bytes is the largest config whose variable, with its final NUL, fits in 128 KiB.
	for _, size := range []int{0, 98_298, 98_299, 98_301, 98_304, 1_000_000} {
		config := &ProxyConfig{RawConfig: make([]byte, size)}
		env, files := config.imageEnv()
		for _, value := range env {
			if len(value)+1 > maxEnvSize {
				t.Errorf("config of %d bytes: variable of %d bytes is too long", size, len(value))
			}
		}
		if copied := len(files) == 1; copied != (size > 98_298) {
			t.Errorf("config of %d bytes: copied as a file = %v", size, copied)
		}
	}
}
