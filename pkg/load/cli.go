package load

import (
	"fmt"
	"runtime"
	"slices"
	"strings"

	depotbuild "github.com/depot/cli/pkg/build"
	"github.com/docker/buildx/build"
	"github.com/docker/buildx/util/platformutil"
	"github.com/moby/buildkit/client"
	"github.com/moby/buildkit/util/progress/progressui"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

// DepotLoadOptions are options to load images from the depot hosted registry.
type DepotLoadOptions struct {
	Project       string               // Depot project name; used to tag images.
	BuildID       string               // Depot build ID; used to tag images.
	IsBake        bool                 // If run from bake, we add the bake target to the image tag.
	ProgressMode  string               // ProgressMode quiet will not print progress.
	UseRegistry   bool                 // If UseRegistry, load build from registry instead of proxy
	PullInfo      *depotbuild.PullInfo // If UseRegistry, the credentials for pulling from registry
	BuildPlatform string               // If set (e.g. "linux/amd64"), used as the pull platform when buildOpt.Platforms is empty.
}

// Options to download from the Depot hosted registry and tag the image with the user provide tag.
type PullOptions struct {
	UserTags      []string // Tags the user wishes the image to have.
	Quiet         bool     // No logs plz
	Username      *string  // If set, use this username for the registry.
	Password      *string  // If set, use this password for the registry.
	ServerAddress *string  // If set, use this server address for the registry.
	Platform      *string  // If set, only pull the image if it matches the platform.
	KeepImage     bool     // If set, do not remove the image after pulling and tagging with user tags.
}

// WithDepotImagePull updates buildOpts to push to the depot user's personal registry.
// allowing us to pull layers in parallel from the depot registry.
func WithDepotImagePull(buildOpts map[string]build.Options, loadOpts DepotLoadOptions) (map[string]build.Options, map[string]PullOptions) {
	toPull := make(map[string]PullOptions)
	for target, buildOpt := range buildOpts {
		if buildOpt.CallFunc != nil {
			continue
		}
		// Gather all tags the user specifies for this image.
		userTags := buildOpt.Tags

		var shouldPull bool
		// As of today (2023-03-15), buildx only supports one export.
		for _, export := range buildOpt.Exports {
			// Only pull if the user asked for an image export.
			if export.Type == "image" {
				shouldPull = true
				if name, ok := export.Attrs["name"]; ok {
					// "name" is a comma separated list of tags to apply to the image.
					userTags = append(userTags, strings.Split(name, ",")...)
				}
			}
		}

		// Without an image export, add one to load from. --load then works
		// together with other outputs, as in buildx.
		isCacheOnly := func(e client.ExportEntry) bool { return e.Type == "cacheonly" }
		if !shouldPull && !slices.ContainsFunc(buildOpt.Exports, isCacheOnly) {
			shouldPull = true
			buildOpt.Exports = append(buildOpt.Exports, client.ExportEntry{Type: "image"})
		}

		buildOpts[target] = buildOpt

		if shouldPull {
			// When we pull we need at least one user tag as no tags means that
			// it would otherwise get removed.
			if len(userTags) == 0 {
				userTags = append(userTags, defaultImageName(loadOpts, target))
			}

			pullOpt := PullOptions{
				UserTags: userTags,
				Quiet:    loadOpts.ProgressMode == string(progressui.QuietMode),
			}

			// Specify a platform to pull when a single platform is used.
			// This ensures Docker pulls the correct architecture manifest
			// even when the build platform differs from the host (e.g.
			// building amd64 on an arm64 Mac), avoiding a slow tarball
			// fallback during fast load.
			platforms := platformutil.Format(buildOpt.Platforms)
			if len(platforms) == 1 {
				platform := platforms[0]
				pullOpt.Platform = &platform
			} else if len(platforms) == 0 && loadOpts.BuildPlatform != "" && loadOpts.BuildPlatform != "dynamic" {
				// When --build-platform is specified but platforms is not set in the
				// compose file, use the build platform so Docker pulls the correct
				// architecture instead of defaulting to the host architecture.
				pullOpt.Platform = &loadOpts.BuildPlatform
			}

			if loadOpts.UseRegistry && loadOpts.PullInfo != nil {
				serverAddress := "registry.depot.dev"
				pullOpt.KeepImage = true
				pullOpt.Username = &loadOpts.PullInfo.Username
				pullOpt.Password = &loadOpts.PullInfo.Password
				pullOpt.ServerAddress = &serverAddress
			}

			toPull[target] = pullOpt
		}
	}

	useOCI := true

	// Don't use OCI mediatypes if pushing to Heroku's registry.
	for _, options := range toPull {
		for _, tag := range options.UserTags {
			if strings.Contains(tag, "registry.heroku.com") {
				useOCI = false
				break
			}
		}
	}

	// Add oci-mediatypes for any image build regardless of whether we are pulling.
	// This gives us more flexibility for future options like estargz.
	for target, buildOpt := range buildOpts {
		for i, export := range buildOpt.Exports {
			if export.Type == "image" {
				if export.Attrs == nil {
					export.Attrs = map[string]string{}
				}

				// To export an image via --load the buildkitd logic requires a name.
				if _, ok := export.Attrs["name"]; !ok {
					export.Attrs["name"] = defaultImageName(loadOpts, target)
				}

				if useOCI {
					export.Attrs["oci-mediatypes"] = "true"
				}

				export.Attrs["depot.export.lease"] = "true"
				export.Attrs["depot.export.image.version"] = "2"
			}
			buildOpt.Exports[i] = export
		}
		buildOpts[target] = buildOpt
	}

	return buildOpts, toPull
}

// For backwards compatibility if the API does not support the depot registry,
// we use the previous buildx behavior of pulling the image via the output docker.
// NOTE: this means that a single tar will be sent from buildkit to the client and
// imported into the docker daemon.  This is quite slow.
func WithDockerLoad(buildOpts map[string]build.Options) map[string]build.Options {
	targetsToLoad := make([]string, 0, len(buildOpts))
	for key := range buildOpts {
		targetsToLoad = append(targetsToLoad, key)
	}
	return WithSelectiveDockerLoad(buildOpts, targetsToLoad)
}

// WithSelectiveDockerLoad returns the options to build again after a fast
// load failed. The first build already wrote every other output, so each
// target to load exports only to Docker and the other targets export nothing.
//
// The docker exporter accepts neither several platforms nor attestations, so
// each target to load builds only the image that a fast load would have loaded.
func WithSelectiveDockerLoad(buildOpts map[string]build.Options, targetsToLoad []string) map[string]build.Options {
	// A target that others use as a context must keep all the platforms they build for.
	linked := map[string]bool{}
	for _, buildOpt := range buildOpts {
		for _, namedContext := range buildOpt.Inputs.NamedContexts {
			if target, ok := strings.CutPrefix(namedContext.Path, "target:"); ok {
				linked[target] = true
			}
		}
	}

	for key, buildOpt := range buildOpts {
		if buildOpt.CallFunc != nil {
			continue
		}
		if slices.Contains(targetsToLoad, key) {
			if len(buildOpt.Platforms) > 1 && !linked[key] {
				buildOpt.Platforms = []ocispecs.Platform{hostPlatform(buildOpt.Platforms)}
			}
			// A nil value disables an attestation.
			attests := make(map[string]*string, len(buildOpt.Attests))
			for name := range buildOpt.Attests {
				attests[name] = nil
			}
			buildOpt.Attests = attests
			buildOpt.Exports = []client.ExportEntry{{Type: "docker", Attrs: map[string]string{}}}
		} else {
			buildOpt.Exports = []client.ExportEntry{{Type: "cacheonly"}}
		}
		buildOpts[key] = buildOpt
	}
	return buildOpts
}

// hostPlatform returns the platform with the architecture of the CLI host, or
// the first platform when there is none, like chooseNodeResponse.
func hostPlatform(platforms []ocispecs.Platform) ocispecs.Platform {
	for _, platform := range platforms {
		if platform.Architecture == runtime.GOARCH {
			return platform
		}
	}
	return platforms[0]
}

// https://github.com/moby/containerd/blob/96c5ae04b6784e180aaeee50fba715ac448ddb0d/reference/docker/reference.go#L27-L31
func defaultImageName(loadOpts DepotLoadOptions, target string) string {
	invalidNameRunes := func(r rune) rune {
		alpha := 'a' <= r && r <= 'z'
		numeric := '0' <= r && r <= '9'
		sep := r == '-' || r == '_' || r == '.'

		if !alpha && !numeric && !sep {
			return -1
		}
		return r
	}

	invalidTagRunes := func(r rune) rune {
		lower := 'a' <= r && r <= 'z'
		upper := 'A' <= r && r <= 'Z'
		numeric := '0' <= r && r <= '9'
		under := r == '_'

		if !lower && !upper && !numeric && !under {
			return -1
		}
		return r
	}

	project := strings.Map(invalidNameRunes, strings.ToLower(loadOpts.Project))
	project = strings.TrimFunc(project, func(r rune) bool {
		return invalidNameRunes(r) == -1
	})

	buildID := strings.Map(invalidTagRunes, strings.ToLower(loadOpts.BuildID))
	target = strings.Map(invalidTagRunes, strings.ToLower(target))

	defaultImageName := fmt.Sprintf("depot-project-%s:build-%s", project, buildID)
	if loadOpts.IsBake {
		defaultImageName = fmt.Sprintf("%s-%s", defaultImageName, target)
	}

	return defaultImageName
}
