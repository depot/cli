package root

import (
	"errors"
	"os"

	"github.com/spf13/cobra"

	agentCmd "github.com/depot/cli/pkg/cmd/agent"
	bakeCmd "github.com/depot/cli/pkg/cmd/bake"
	"github.com/depot/cli/pkg/cmd/blog"
	buildCmd "github.com/depot/cli/pkg/cmd/build"
	"github.com/depot/cli/pkg/cmd/buildkitregistryproxy"
	"github.com/depot/cli/pkg/cmd/builds"
	cacheCmd "github.com/depot/cli/pkg/cmd/cache"
	cargoCmd "github.com/depot/cli/pkg/cmd/cargo"
	"github.com/depot/cli/pkg/cmd/checks"
	ciCmd "github.com/depot/cli/pkg/cmd/ci"
	codeCmd "github.com/depot/cli/pkg/cmd/code"
	dockerCmd "github.com/depot/cli/pkg/cmd/docker"
	"github.com/depot/cli/pkg/cmd/exec"
	"github.com/depot/cli/pkg/cmd/gocache"
	"github.com/depot/cli/pkg/cmd/image"
	initCmd "github.com/depot/cli/pkg/cmd/init"
	"github.com/depot/cli/pkg/cmd/jobs"
	"github.com/depot/cli/pkg/cmd/list"
	loginCmd "github.com/depot/cli/pkg/cmd/login"
	logout "github.com/depot/cli/pkg/cmd/logout"
	"github.com/depot/cli/pkg/cmd/mr"
	"github.com/depot/cli/pkg/cmd/org"
	"github.com/depot/cli/pkg/cmd/packages"
	"github.com/depot/cli/pkg/cmd/projects"
	"github.com/depot/cli/pkg/cmd/pull"
	"github.com/depot/cli/pkg/cmd/pulltoken"
	"github.com/depot/cli/pkg/cmd/push"
	"github.com/depot/cli/pkg/cmd/registry"
	"github.com/depot/cli/pkg/cmd/release"
	sandboxCmd "github.com/depot/cli/pkg/cmd/sandbox"
	testsCmd "github.com/depot/cli/pkg/cmd/tests"
	"github.com/depot/cli/pkg/cmd/usage"
	versionCmd "github.com/depot/cli/pkg/cmd/version"
	"github.com/depot/cli/pkg/config"
)

func NewCmdRoot(version, buildDate string) *cobra.Command {
	var dockerConfig string

	var cmd = &cobra.Command{
		Use:          "depot <command> [flags]",
		Short:        "Depot CLI",
		SilenceUsage: true,

		Run: func(cmd *cobra.Command, args []string) {
			_ = cmd.Usage()
		},

		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			if dockerConfig != "" {
				os.Setenv("DOCKER_CONFIG", dockerConfig)
			}
		},
	}

	// Initialize config
	_ = config.NewConfig()

	formattedVersion := versionCmd.Format(version, buildDate)
	cmd.SetVersionTemplate(formattedVersion)
	cmd.Version = formattedVersion
	cmd.Flags().Bool("version", false, "Print the version and exit")

	cmd.PersistentFlags().StringVar(&dockerConfig, "config", "", "Override the location of Docker client config files")
	_ = cmd.PersistentFlags().MarkHidden("config")

	// Child commands
	cmd.AddCommand(agentCmd.NewCmdAgent())
	cmd.AddCommand(bakeCmd.NewCmdBake())
	cmd.AddCommand(blog.NewCmdBlog())
	cmd.AddCommand(buildCmd.NewCmdBuild())
	cmd.AddCommand(builds.NewCmdBuilds())
	cmd.AddCommand(cacheCmd.NewCmdCache())
	cmd.AddCommand(cargoCmd.NewCmdCargo())
	cmd.AddCommand(newRetiredClaudeCommand())
	cmd.AddCommand(image.NewCmdImage())
	cmd.AddCommand(initCmd.NewCmdInit())
	cmd.AddCommand(list.NewCmdList())
	cmd.AddCommand(jobs.NewCmdJobs())
	cmd.AddCommand(loginCmd.NewCmdLogin())
	cmd.AddCommand(logout.NewCmdLogout())
	cmd.AddCommand(pull.NewCmdPull())
	cmd.AddCommand(pulltoken.NewCmdPullToken())
	cmd.AddCommand(push.NewCmdPush())
	cmd.AddCommand(versionCmd.NewCmdVersion(version, buildDate))
	cmd.AddCommand(dockerCmd.NewCmdConfigureDocker())
	cmd.AddCommand(registry.NewCmdRegistry())
	cmd.AddCommand(buildkitregistryproxy.NewCmdBuildkitRegistryProxy())
	cmd.AddCommand(org.NewCmdOrg())
	cmd.AddCommand(usage.NewCmdUsage())
	cmd.AddCommand(packages.NewCmdPackages())
	cmd.AddCommand(projects.NewCmdProjects())
	cmd.AddCommand(gocache.NewCmdGoCache())
	cmd.AddCommand(exec.NewCmdExec())
	cmd.AddCommand(ciCmd.NewCmdCI())
	cmd.AddCommand(checks.NewCmdChecks())
	cmd.AddCommand(codeCmd.NewCmdCode())
	cmd.AddCommand(mr.NewCmdMR())
	cmd.AddCommand(release.NewCmdRelease())
	cmd.AddCommand(sandboxCmd.NewCmdSandbox())
	cmd.AddCommand(testsCmd.NewCmdTests())

	return cmd
}

func newRetiredClaudeCommand() *cobra.Command {
	const message = "depot claude has been retired; use Depot Managed Agents instead: https://depot.dev/docs/managed-agents/claude-code-self-hosted"
	return &cobra.Command{
		Use:                "claude",
		Short:              "Use Depot Managed Agents instead",
		Long:               message,
		Hidden:             true,
		DisableFlagParsing: true,
		Args:               cobra.ArbitraryArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return errors.New(message)
		},
	}
}
