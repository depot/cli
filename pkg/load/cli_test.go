package load

import (
	"runtime"
	"testing"

	"github.com/docker/buildx/build"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestWithSelectiveDockerLoadBuildsOnlyTheHostImage(t *testing.T) {
	host := ocispecs.Platform{OS: "linux", Architecture: runtime.GOARCH}
	other := ocispecs.Platform{OS: "linux", Architecture: "s390x"}
	both := []ocispecs.Platform{other, host}
	sbom := ""

	got := WithSelectiveDockerLoad(map[string]build.Options{
		"app":     {Platforms: both, Attests: map[string]*string{"sbom": &sbom}},
		"foreign": {Platforms: []ocispecs.Platform{other, {OS: "linux", Architecture: "ppc64le"}}},
		"base":    {Platforms: both},
		"dep": {Platforms: both, Attests: map[string]*string{"sbom": &sbom}, Inputs: build.Inputs{
			NamedContexts: map[string]build.NamedContext{"base": {Path: "target:base"}},
		}},
	}, []string{"app", "foreign", "base"})

	if p := got["app"].Platforms; len(p) != 1 || p[0].Architecture != host.Architecture {
		t.Errorf("app platforms = %v, want only the host platform", p)
	}
	if v, ok := got["app"].Attests["sbom"]; !ok || v != nil {
		t.Errorf("app attestations = %v, want sbom disabled", got["app"].Attests)
	}
	if p := got["foreign"].Platforms; len(p) != 1 || p[0].Architecture != other.Architecture {
		t.Errorf("foreign platforms = %v, want only the first platform", p)
	}
	if p := got["base"].Platforms; len(p) != 2 {
		t.Errorf("base platforms = %v, want all because dep uses it as a context", p)
	}
	if len(got["dep"].Platforms) != 2 || got["dep"].Attests["sbom"] == nil || got["dep"].Exports[0].Type != "cacheonly" {
		t.Errorf("dep = %+v, want only its exports changed", got["dep"])
	}
}

func Test_defaultImageName(t *testing.T) {
	type args struct {
		loadOpts DepotLoadOptions
		target   string
	}
	tests := []struct {
		name string
		args args
		want string
	}{
		{
			name: "Uppercase project name is converted to lowercase",
			args: args{
				loadOpts: DepotLoadOptions{
					Project: "FOO",
					BuildID: "bar",
				},
			},
			want: "depot-project-foo:build-bar",
		},
		{
			name: "Uppercase build id name is converted to lowercase",
			args: args{
				loadOpts: DepotLoadOptions{
					Project: "foo",
					BuildID: "BAR",
				},
			},
			want: "depot-project-foo:build-bar",
		},
		{
			name: "Removes invalid characters from project name",
			args: args{
				loadOpts: DepotLoadOptions{
					Project: "FOO!@#$%^&*()",
					BuildID: "BAR",
				},
			},
			want: "depot-project-foo:build-bar",
		},
		{
			name: "Removes invalid characters from build id",
			args: args{
				loadOpts: DepotLoadOptions{
					Project: "FOO._-",
					BuildID: "BAR!@#$%^&*()_",
					IsBake:  true,
				},
				target: "HOWDY#_",
			},
			want: "depot-project-foo._-:build-bar_-howdy_",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := defaultImageName(tt.args.loadOpts, tt.args.target); got != tt.want {
				t.Errorf("defaultImageName() = %v, want %v", got, tt.want)
			}
		})
	}
}
