package ci

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/depot/cli/pkg/api"
	"github.com/depot/cli/pkg/config"
	"github.com/depot/cli/pkg/helpers"
	civ1 "github.com/depot/cli/pkg/proto/depot/ci/v1"
	"github.com/depot/cli/pkg/pty"
	"github.com/docker/go-units"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

const cacheBaseURL = "https://cache.depot.dev"

var ciListRuns = api.CIListRuns

func NewCmdRun() *cobra.Command {
	var (
		orgID        string
		token        string
		workflowPath string
		jobNames     []string
		sshAfterStep int
		ssh          bool
		repoFlag     string
		forgeFlag    string
		follow       bool
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run a local CI workflow",
		Long: `Run a local CI workflow YAML via the Depot CI API.

If there are local changes relative to the remote state of your branch, they are
automatically uploaded as a patch and applied during the workflow run. For pushed
branches, the patch contains only unpushed changes; for unpushed branches, the
patch is relative to the default branch. The patch includes untracked files that
git does not ignore, and the command lists them before the upload.

Repositories are detected from GitHub, Origin, and Entire git remotes.
Use --forge when more than one supported source is configured.
Use --forge depot to run a Depot Code repository.`,
		Example: `  # Run a workflow
  depot ci run --workflow .depot/workflows/ci.yml

  # Run specific jobs
  depot ci run --workflow .depot/workflows/ci.yml --job build --job test

  # Run a job and connect to its terminal via SSH
  depot ci run --workflow .depot/workflows/ci.yml --job build --ssh

  # Debug with tmate after a specific step
  depot ci run --workflow .depot/workflows/ci.yml --job build --ssh-after-step 3

  # Run a workflow from a Depot Code repository
  depot ci run --workflow .depot/workflows/ci.yml --forge depot`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workflowPath == "" {
				return cmd.Help()
			}

			ctx := cmd.Context()

			if sshAfterStep > 0 && len(jobNames) != 1 {
				return fmt.Errorf("--ssh-after-step requires exactly one --job")
			}

			if ssh && len(jobNames) != 1 {
				return fmt.Errorf("--ssh requires exactly one --job")
			}

			if ssh && sshAfterStep > 0 {
				return fmt.Errorf("--ssh and --ssh-after-step are mutually exclusive")
			}

			if follow && (ssh || sshAfterStep > 0) {
				return fmt.Errorf("--follow cannot be combined with --ssh/--ssh-after-step")
			}

			if orgID == "" {
				orgID = config.GetCurrentOrganization()
			}

			tokenVal, err := helpers.ResolveOrgAuth(ctx, token)
			if err != nil {
				return err
			}
			if tokenVal == "" {
				return fmt.Errorf("missing API token, please run `depot login`")
			}

			// Load and parse workflow YAML
			workflowBytes, err := os.ReadFile(workflowPath)
			if err != nil {
				return fmt.Errorf("failed to read workflow file: %w", err)
			}

			var workflow map[string]interface{}
			if err := yaml.Unmarshal(workflowBytes, &workflow); err != nil {
				return fmt.Errorf("failed to parse workflow YAML: %w", err)
			}

			jobsRaw, ok := workflow["jobs"]
			if !ok {
				return fmt.Errorf("workflow has no 'jobs' key")
			}
			jobs, ok := jobsRaw.(map[string]interface{})
			if !ok {
				return fmt.Errorf("workflow 'jobs' is not a map")
			}

			allJobNames := make([]string, 0, len(jobs))
			for name := range jobs {
				allJobNames = append(allJobNames, name)
			}

			// Validate requested jobs exist
			for _, name := range jobNames {
				if _, exists := jobs[name]; !exists {
					return fmt.Errorf("job %q not found in workflow. Available jobs: %s", name, strings.Join(allJobNames, ", "))
				}
			}

			// Determine which jobs to include
			selectedJobs := jobNames
			if len(selectedJobs) == 0 {
				selectedJobs = allJobNames
			}

			// Pare workflow to selected jobs (plus transitive dependencies) if a subset was specified
			if len(jobNames) > 0 {
				needed := resolveJobDeps(jobs, jobNames)
				paredJobs := make(map[string]interface{})
				for name := range needed {
					paredJobs[name] = jobs[name]
				}
				workflow["jobs"] = paredJobs
				jobs = paredJobs

				// Update selectedJobs to include deps for display
				selectedJobs = make([]string, 0, len(needed))
				for name := range needed {
					selectedJobs = append(selectedJobs, name)
				}
			}

			// Resolve repo from git remote (or --repo flag)
			workflowDir := filepath.Dir(workflowPath)
			if !filepath.IsAbs(workflowDir) {
				cwd, _ := os.Getwd()
				workflowDir = filepath.Join(cwd, workflowDir)
			}

			repository, err := resolveRunRepository(workflowDir, repoFlag, forgeFlag)
			if err != nil {
				return err
			}

			// Detect local changes as a patch
			patch, err := detectPatch(workflowDir)
			if err != nil {
				return err
			}

			var workspacePatchKey string
			if patch != nil {
				if err := validateWorkspacePatch(patch); err != nil {
					return err
				}
				workspacePatchKey = patchWorkspaceCacheKey(patch)
				fmt.Printf("Base: %s\n", patch.baseBranch)
				fmt.Printf("Merge base: %s\n", patch.mergeBase)
				fmt.Printf("Patch size: %d bytes\n", len(patch.content))
				fmt.Printf("Cache key: %s\n", workspacePatchKey)

				if err := api.UploadCacheEntry(ctx, tokenVal, orgID, workspacePatchKey, []byte(patch.content)); err != nil {
					return fmt.Errorf("failed to upload patch: %w", err)
				}
				fmt.Println("Patch uploaded to Depot Cache")

				// Inject patch step into each selected job that has actions/checkout
				for _, jobName := range selectedJobs {
					injectPatchStep(jobs, jobName, patch.mergeBase, patchWorkspacePath(patch), repository.forge, repository.checkoutName())
				}
			}

			// Insert tmate debug step if requested
			if sshAfterStep > 0 {
				jobName := jobNames[0]
				if err := injectTmateStep(jobs, jobName, sshAfterStep, patch != nil, repository.checkoutName()); err != nil {
					return err
				}
			}

			fmt.Printf("Repo: %s\n", repository.repo)
			if len(jobNames) > 0 {
				fmt.Printf("Jobs: %s\n", strings.Join(selectedJobs, ", "))
			} else {
				fmt.Printf("Jobs: (all) %s\n", strings.Join(selectedJobs, ", "))
			}
			if patch != nil {
				fmt.Printf("Checking out commit: %s\n", patch.mergeBase)
			}
			if sshAfterStep > 0 {
				fmt.Printf("Inserting tmate step after step %d\n", sshAfterStep)
			}
			headSHA, headErr := resolveHEAD(workflowDir)
			headOK := headErr == nil
			if headOK {
				fmt.Printf("HEAD: %s\n", headSHA)
			}
			fmt.Println()

			// Serialize workflow back to YAML
			yamlBytes, err := yaml.Marshal(workflow)
			if err != nil {
				return fmt.Errorf("failed to serialize workflow: %w", err)
			}

			req := &civ1.RunRequest{
				Repo:            repository.repo,
				Forge:           repository.forge,
				WorkflowContent: []string{string(yamlBytes)},
			}
			setRunRequestGitContext(req, patch, headSHA, headOK, workspacePatchKey, resolveHEADRef(workflowDir))

			resp, err := api.CIRun(ctx, tokenVal, orgID, req)
			if err != nil {
				return fmt.Errorf("failed to start CI run: %w", err)
			}

			fmt.Printf("Org: %s\n", resp.OrgId)
			fmt.Printf("Run: %s\n", resp.RunId)
			fmt.Println()

			if ssh {
				fmt.Printf("Waiting for job to start and connecting via SSH...\n")
				sandboxID, sessionID, err := waitForSandbox(ctx, tokenVal, orgID, resp.RunId, jobNames[0], "")
				if err != nil {
					return err
				}
				return pty.Run(ctx, pty.SessionOptions{
					Token:     tokenVal,
					OrgID:     orgID,
					SandboxID: sandboxID,
					SessionID: sessionID,
				})
			}

			if sshAfterStep > 0 {
				fmt.Fprintf(os.Stderr, "Waiting for tmate session to start...\n")
				sshTarget, err := waitForTmateSSH(ctx, tokenVal, orgID, resp.RunId, jobNames[0])
				if err != nil {
					return err
				}
				if !helpers.IsTerminal() {
					fmt.Printf("ssh %s\n", sshTarget)
					return nil
				}
				fmt.Fprintf(os.Stderr, "Connecting: ssh %s\n", sshTarget)
				return execSSH(sshTarget)
			}

			if follow {
				// Pass a job selector only when exactly one job was requested;
				// otherwise let the logs resolver auto-select or prompt.
				jobKey := ""
				if len(jobNames) == 1 {
					jobKey = jobNames[0]
				}
				return followRunLogs(ctx, tokenVal, orgID, resp.RunId, jobKey, "", logOutputOptions{}, cmd.OutOrStdout(), cmd.ErrOrStderr())
			}

			orgFlag := ""
			if cmd.Flags().Changed("org") {
				orgFlag = " --org " + orgID
			}
			fmt.Printf("Check status:  depot ci status %s%s\n", resp.RunId, orgFlag)
			fmt.Printf("View in Depot: https://depot.dev/orgs/%s/workflows/%s\n", resp.OrgId, resp.RunId)

			return nil
		},
	}

	cmd.Flags().StringVar(&orgID, "org", "", "Organization ID (required when user is a member of multiple organizations)")
	cmd.Flags().StringVar(&token, "token", "", "Depot API token")
	cmd.Flags().StringVar(&workflowPath, "workflow", "", "Path to workflow YAML file")
	cmd.Flags().StringSliceVar(&jobNames, "job", nil, "Job name(s) to run (repeatable; omit to run all)")
	cmd.Flags().IntVar(&sshAfterStep, "ssh-after-step", 0, "1-based step index to insert a tmate debug step after (requires single --job)")
	cmd.Flags().BoolVar(&ssh, "ssh", false, "Start the run and connect to the job's sandbox via interactive terminal (requires single --job)")
	cmd.Flags().StringVar(&repoFlag, "repo", "", "Repository name to use instead of detecting from git remotes")
	cmd.Flags().StringVar(&forgeFlag, "forge", "", "Repository forge: github, origin, depot, or entire")
	cmd.Flags().BoolVarP(&follow, "follow", "f", false, "Follow live logs")

	cmd.AddCommand(NewCmdRunList())
	cmd.AddCommand(NewCmdRunShow())

	return cmd
}

func resolveHEAD(workflowDir string) (string, error) {
	out, err := exec.Command("git", "-C", workflowDir, "rev-parse", "HEAD").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// resolveHEADRef returns the branch HEAD points at (e.g. "refs/heads/feature"), or "" when detached.
func resolveHEADRef(workflowDir string) string {
	out, err := exec.Command("git", "-C", workflowDir, "symbolic-ref", "-q", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// maxWorkspacePatchBytes is the largest object the Depot Cache accepts in one
// upload part, which is how UploadCacheEntry sends the patch.
var maxWorkspacePatchBytes int64 = 5 << 30

const listedUntrackedFilesLimit = 20

type patchInfo struct {
	baseBranch     string
	mergeBase      string
	content        string
	untrackedFiles []untrackedFile
}

type untrackedFile struct {
	path string
	size int64
}

// validateWorkspacePatch returns an error if a detected patch cannot be uploaded safely.
// patch must be non-nil (callers invoke this only when patch != nil).
func validateWorkspacePatch(patch *patchInfo) error {
	if patch == nil {
		return fmt.Errorf("internal error: validateWorkspacePatch called with nil patch")
	}
	if patch.mergeBase == "" {
		return fmt.Errorf("cannot upload workspace patch: empty merge base")
	}
	if int64(len(patch.content)) > maxWorkspacePatchBytes {
		return fmt.Errorf("cannot upload workspace patch: it is %s, more than the %s limit%s",
			units.BytesSize(float64(len(patch.content))), units.BytesSize(float64(maxWorkspacePatchBytes)), largestUntrackedFilesHint(patch.untrackedFiles))
	}
	return nil
}

// The direct download route maps its request path to a hex-encoded generic cache key.
func patchWorkspaceCacheKey(patch *patchInfo) string {
	if patch == nil {
		return ""
	}
	return "generic" + hex.EncodeToString([]byte("/"+patchWorkspacePath(patch)))
}

func patchWorkspacePath(patch *patchInfo) string {
	prefix := patch.mergeBase
	if len(prefix) > 12 {
		prefix = prefix[:12]
	}
	sum := sha256.Sum256([]byte(patch.content))
	patchHash := fmt.Sprintf("%x", sum)[:16]
	return fmt.Sprintf("patch/%s/%s", prefix, patchHash)
}

// setRunRequestGitContext sets RunRequest Sha and, when a workspace patch was uploaded,
// WorkspacePatchCacheKey. workspacePatchKey must be the exact string passed to UploadCacheEntry
// (empty when patch == nil). headRef is the local branch, sent for test
// results attribution only when a sha is sent.
func setRunRequestGitContext(req *civ1.RunRequest, patch *patchInfo, headSHA string, headOK bool, workspacePatchKey string, headRef string) {
	if patch != nil {
		mb := patch.mergeBase
		req.Sha = &mb
		key := workspacePatchKey
		req.WorkspacePatchCacheKey = &key
	} else if headOK {
		sha := headSHA
		req.Sha = &sha
	}
	if req.GetSha() != "" && headRef != "" {
		req.Ref = &headRef
	}
}

// findMergeBase picks the best base commit for patch generation.
//
// If the current branch has been pushed (origin/<branch> exists locally),
// we use its SHA as the merge base — the patch is just unpushed local changes.
// Otherwise we fall back to the merge base with the default branch (origin/main).
//
// We use the local tracking ref (origin/<branch>), not a live fetch, because
// the user may not have pulled — the tracking ref reflects what they last fetched,
// which is guaranteed to exist on GitHub.
func findMergeBase(workflowDir string) (baseBranch string, mergeBase string, err error) {
	// Try the current branch's remote tracking ref first
	branchOut, err := exec.Command("git", "-C", workflowDir, "rev-parse", "--abbrev-ref", "HEAD").Output()
	if err == nil {
		branch := strings.TrimSpace(string(branchOut))
		if branch != "" && branch != "HEAD" { // not detached
			remoteBranch := "origin/" + branch
			// Verify the remote branch exists
			_, err := exec.Command("git", "-C", workflowDir, "rev-parse", "--verify", remoteBranch).Output()
			if err == nil {
				// Use merge-base to find common ancestor
				shaOut, err := exec.Command("git", "-C", workflowDir, "merge-base", "HEAD", remoteBranch).Output()
				if err == nil {
					sha := strings.TrimSpace(string(shaOut))
					if sha != "" {
						return remoteBranch, sha, nil
					}
				}
			}
		}
	}

	// Fall back to merge base with default branch
	defaultBranchOut, err := exec.Command("git", "-C", workflowDir, "symbolic-ref", "refs/remotes/origin/HEAD").Output()
	if err != nil {
		return "", "", fmt.Errorf("cannot determine default branch: %w", err)
	}
	defaultRef := strings.TrimSpace(string(defaultBranchOut))
	defaultBranch := strings.TrimPrefix(defaultRef, "refs/remotes/")

	mergeBaseOut, err := exec.Command("git", "-C", workflowDir, "merge-base", "HEAD", defaultBranch).Output()
	if err != nil {
		return "", "", fmt.Errorf("cannot find merge base with %s: %w", defaultBranch, err)
	}

	return defaultBranch, strings.TrimSpace(string(mergeBaseOut)), nil
}

func detectPatch(workflowDir string) (*patchInfo, error) {
	baseBranch, mergeBase, err := findMergeBase(workflowDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not determine merge base, skipping patch: %v\n", err)
		return nil, nil
	}

	repoRoot := resolveRepoRoot(workflowDir)
	if repoRoot == "" {
		repoRoot = workflowDir
	}

	untrackedFiles := findUntrackedFiles(repoRoot)
	var untrackedBytes int64
	for _, file := range untrackedFiles {
		untrackedBytes += file.size
	}
	if untrackedBytes > maxWorkspacePatchBytes {
		return nil, fmt.Errorf("cannot upload workspace patch: its untracked files are %s, more than the %s limit%s",
			units.BytesSize(float64(untrackedBytes)), units.BytesSize(float64(maxWorkspacePatchBytes)), largestUntrackedFilesHint(untrackedFiles))
	}

	diff := exec.Command("git", "-C", workflowDir, "diff", "--binary", "--no-ext-diff", mergeBase)
	if len(untrackedFiles) > 0 {
		indexDir, err := os.MkdirTemp("", "depot-ci-index-")
		if err == nil {
			defer os.RemoveAll(indexDir)
			indexDir, err = filepath.Abs(indexDir)
		}
		if err == nil {
			indexFile := filepath.Join(indexDir, "index")
			err = writeIntentToAddIndex(repoRoot, indexFile, untrackedFiles)
			diff.Env = append(os.Environ(), "GIT_INDEX_FILE="+indexFile)
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to add untracked files to the patch: %v\n", err)
			untrackedFiles = nil
			diff.Env = nil
		}
	}

	diffOut, err := diff.Output()
	if err != nil {
		return nil, nil
	}

	content := string(diffOut)
	if strings.TrimSpace(content) == "" {
		return nil, nil
	}

	printUntrackedFiles(untrackedFiles)

	return &patchInfo{
		baseBranch:     baseBranch,
		mergeBase:      mergeBase,
		content:        content,
		untrackedFiles: untrackedFiles,
	}, nil
}

// writeIntentToAddIndex writes a copy of the git index to indexFile in which
// the untracked files are marked intent-to-add, so that git diff shows them.
// The user's own index does not change, even when the command is interrupted.
func writeIntentToAddIndex(repoRoot, indexFile string, files []untrackedFile) error {
	out, err := exec.Command("git", "-C", repoRoot, "rev-parse", "--git-path", "index").Output()
	if err != nil {
		return fmt.Errorf("find the git index: %w", err)
	}
	indexPath := strings.TrimSpace(string(out))
	if !filepath.IsAbs(indexPath) {
		indexPath = filepath.Join(repoRoot, indexPath)
	}
	index, err := os.ReadFile(indexPath)
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	} else if err == nil {
		err = copyIndexFile(indexPath, indexFile, index)
	}
	if err != nil {
		return err
	}

	paths := make([]string, len(files))
	for i, file := range files {
		paths[i] = file.path
	}
	return runGitWithPathspecs(repoRoot, indexFile, paths, "-c", "core.splitIndex=false", "add", "--intent-to-add")
}

// copyIndexFile keeps the modification time of the index in the copy. Git
// compares file contents for entries changed in the same second as the index
// was written, and it finds those entries by the modification time.
func copyIndexFile(indexPath, indexFile string, index []byte) error {
	info, err := os.Stat(indexPath)
	if err != nil {
		return err
	}
	if err := os.WriteFile(indexFile, index, 0600); err != nil {
		return err
	}
	return os.Chtimes(indexFile, info.ModTime(), info.ModTime())
}

// runGitWithPathspecs runs a git command with the given index file on literal
// paths, given on standard input so that a long list cannot exceed the argument
// size limit. Git before 2.25 has no --pathspec-from-file and exits with status
// 129, so the paths are then given as arguments.
func runGitWithPathspecs(repoRoot, indexFile string, paths []string, args ...string) error {
	gitArgs := slices.Concat([]string{"-C", repoRoot}, args)
	env := append(os.Environ(), "GIT_LITERAL_PATHSPECS=1", "GIT_INDEX_FILE="+indexFile)

	cmd := exec.Command("git", slices.Concat(gitArgs, []string{"--pathspec-from-file=-", "--pathspec-file-nul"})...)
	cmd.Env = env
	cmd.Stdin = strings.NewReader(strings.Join(paths, "\x00"))
	err := cmd.Run()

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 129 {
		cmd = exec.Command("git", slices.Concat(gitArgs, []string{"--"}, paths)...)
		cmd.Env = env
		return cmd.Run()
	}
	return err
}

func resolveRepoRoot(dir string) string {
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// findUntrackedFiles returns the untracked files that git does not ignore.
// It leaves out nested git repositories, which git lists as directories.
func findUntrackedFiles(repoRoot string) []untrackedFile {
	out, err := exec.Command("git", "-C", repoRoot, "ls-files", "-z", "--others", "--exclude-standard").Output()
	if err != nil {
		return nil
	}
	var files []untrackedFile
	for _, path := range strings.Split(string(out), "\x00") {
		if path == "" || strings.HasSuffix(path, "/") {
			continue
		}
		file := untrackedFile{path: path}
		if info, err := os.Lstat(filepath.Join(repoRoot, path)); err == nil {
			file.size = info.Size()
		}
		files = append(files, file)
	}
	return files
}

func printUntrackedFiles(files []untrackedFile) {
	if len(files) == 0 {
		return
	}
	noun := "files"
	if len(files) == 1 {
		noun = "file"
	}
	fmt.Fprintf(os.Stderr, "Including %d untracked %s in the patch:\n", len(files), noun)
	for _, file := range files[:min(len(files), listedUntrackedFilesLimit)] {
		fmt.Fprintf(os.Stderr, "  %s\n", file.path)
	}
	if len(files) > listedUntrackedFilesLimit {
		fmt.Fprintf(os.Stderr, "  and %d more\n", len(files)-listedUntrackedFilesLimit)
	}
}

func largestUntrackedFilesHint(files []untrackedFile) string {
	if len(files) == 0 {
		return ""
	}
	largest := slices.Clone(files)
	slices.SortFunc(largest, func(a, b untrackedFile) int { return cmp.Compare(b.size, a.size) })
	var hint strings.Builder
	hint.WriteString(". Largest untracked files in the patch (add them to .gitignore or move them out of the repository):")
	for _, file := range largest[:min(len(largest), 5)] {
		fmt.Fprintf(&hint, "\n  %s (%s)", file.path, units.BytesSize(float64(file.size)))
	}
	return hint.String()
}

// resolveJobDeps returns the set of job names that must be included to satisfy
// the transitive `needs` dependencies of the requested jobs.
func resolveJobDeps(allJobs map[string]interface{}, requested []string) map[string]struct{} {
	needed := make(map[string]struct{})
	var walk func(name string)
	walk = func(name string) {
		if _, ok := needed[name]; ok {
			return
		}
		jobRaw, exists := allJobs[name]
		if !exists {
			return
		}
		needed[name] = struct{}{}
		job, ok := jobRaw.(map[string]interface{})
		if !ok {
			return
		}
		switch deps := job["needs"].(type) {
		case string:
			walk(deps)
		case []interface{}:
			for _, d := range deps {
				if s, ok := d.(string); ok {
					walk(s)
				}
			}
		}
	}
	for _, name := range requested {
		walk(name)
	}
	return needed
}

// workflowCheckoutIndex returns the first actions/checkout step that checks out
// repo: one with no repository input, ${{ github.repository }}, or a literal
// equal to repo. Other expressions may name any repository, so they never
// match. An empty repo matches every checkout.
func workflowCheckoutIndex(steps []interface{}, repo string) int {
	for i, stepRaw := range steps {
		step, ok := stepRaw.(map[string]interface{})
		if !ok {
			continue
		}
		uses, ok := step["uses"].(string)
		if !ok || !strings.HasPrefix(uses, "actions/checkout") {
			continue
		}
		with, _ := step["with"].(map[string]interface{})
		other, ok := with["repository"].(string)
		if repo == "" || !ok || strings.EqualFold(other, repo) || strings.ReplaceAll(other, " ", "") == "${{github.repository}}" {
			return i
		}
	}
	return -1
}

func injectPatchStep(jobs map[string]interface{}, jobName, mergeBase, workspacePatchPath string, forge civ1.Forge, repo string) {
	jobRaw, ok := jobs[jobName]
	if !ok {
		return
	}
	job, ok := jobRaw.(map[string]interface{})
	if !ok {
		return
	}
	stepsRaw, ok := job["steps"]
	if !ok {
		if _, ok := job["uses"].(string); !ok {
			fmt.Fprintf(os.Stderr, "Warning: job %q has no steps, skipping patch injection.\n", jobName)
		}
		return
	}
	steps, ok := stepsRaw.([]interface{})
	if !ok {
		return
	}

	checkoutIndex := workflowCheckoutIndex(steps, repo)
	if checkoutIndex == -1 {
		fmt.Fprintf(os.Stderr, "Warning: job %q has no actions/checkout step for the workflow repository; local changes were not applied.\n", jobName)
		return
	}

	// Modify checkout step to check out the merge-base commit. Depot Code runs
	// leave it alone: Depot CI only checks out from Depot Code when the checkout
	// step has no inputs, and that checkout already uses the run's SHA, which is
	// the merge base.
	if forge != civ1.Forge_FORGE_DEPOT_CODE {
		checkoutStep := steps[checkoutIndex].(map[string]interface{})
		withMap, ok := checkoutStep["with"].(map[string]interface{})
		if !ok {
			withMap = make(map[string]interface{})
			checkoutStep["with"] = withMap
		}
		withMap["ref"] = mergeBase
	}

	// Create patch application step
	patchStep := map[string]interface{}{
		"name": "Apply local patch from Depot Cache",
		"run": fmt.Sprintf(`set -euo pipefail
echo "Downloading patch..."
curl -fsSL -H "Authorization: Bearer $DEPOT_TOKEN" "%s/%s" -o /tmp/local.patch

echo "Applying patch..."
git apply --allow-empty /tmp/local.patch
rm /tmp/local.patch
echo "Patch applied successfully"`, cacheBaseURL, workspacePatchPath),
		"env": map[string]interface{}{
			"DEPOT_TOKEN": "${{ secrets.DEPOT_TOKEN }}",
		},
	}

	// Insert patch step after checkout
	newSteps := make([]interface{}, 0, len(steps)+1)
	newSteps = append(newSteps, steps[:checkoutIndex+1]...)
	newSteps = append(newSteps, patchStep)
	newSteps = append(newSteps, steps[checkoutIndex+1:]...)
	job["steps"] = newSteps
}

func injectTmateStep(jobs map[string]interface{}, jobName string, afterStep int, patchInjected bool, repo string) error {
	jobRaw, ok := jobs[jobName]
	if !ok {
		return fmt.Errorf("job %q not found", jobName)
	}
	job, ok := jobRaw.(map[string]interface{})
	if !ok {
		return fmt.Errorf("job %q is not a map", jobName)
	}
	stepsRaw, ok := job["steps"]
	if !ok {
		return fmt.Errorf("job %q has no steps", jobName)
	}
	steps, ok := stepsRaw.([]interface{})
	if !ok {
		return fmt.Errorf("job %q steps is not a list", jobName)
	}

	tmateStep := map[string]interface{}{
		"uses": "mxschmitt/action-tmate@v3",
		"with": map[string]interface{}{
			"limit-access-to-actor": "false",
		},
	}

	insertAt := afterStep
	if patchInjected {
		// Find checkout index to adjust for the injected patch step
		checkoutIndex := workflowCheckoutIndex(steps, repo)
		if checkoutIndex != -1 && afterStep > checkoutIndex {
			insertAt = afterStep + 1
		}
	}

	if insertAt > len(steps) {
		return fmt.Errorf("--ssh-after-step %d is out of range (workflow has %d steps)", afterStep, len(steps))
	}

	newSteps := make([]interface{}, 0, len(steps)+1)
	newSteps = append(newSteps, steps[:insertAt]...)
	newSteps = append(newSteps, tmateStep)
	newSteps = append(newSteps, steps[insertAt:]...)
	job["steps"] = newSteps

	return nil
}

// waitForTmateSSH polls the job's logs until the tmate SSH connection string
// appears, then returns the SSH target (e.g. "user@nyc1.tmate.io").
func waitForTmateSSH(ctx context.Context, token, orgID, runID, jobKey string) (string, error) {
	const pollInterval = 3 * time.Second
	const timeout = 10 * time.Minute

	tmatePattern := regexp.MustCompile(`SSH: ssh (\S+@\S+\.tmate\.io)`)
	deadline := time.Now().Add(timeout)

	const (
		stateInit = iota
		stateWaitingForJob
		stateWaitingForStart
		stateWaitingForLogs
	)
	currentState := stateInit

	for {
		if time.Now().After(deadline) {
			return "", fmt.Errorf("timed out waiting for tmate session (waited %s)", timeout)
		}

		resp, err := api.CIGetRunStatus(ctx, token, orgID, runID)
		if err != nil {
			return "", fmt.Errorf("failed to get run status: %w", err)
		}

		targetJob, err := findJob(resp, jobKey, "")
		if err != nil {
			if isRetryableJobError(err) {
				if resp.Status == "finished" || resp.Status == "failed" || resp.Status == "cancelled" {
					return "", fmt.Errorf("%s (run status: %s)", err, resp.Status)
				}
				if currentState != stateWaitingForJob {
					fmt.Fprintf(os.Stderr, "Waiting for job to be created...\n")
					currentState = stateWaitingForJob
				}
				select {
				case <-ctx.Done():
					return "", ctx.Err()
				case <-time.After(pollInterval):
				}
				continue
			}
			return "", err
		}

		// Latch the resolved job key so subsequent polls use exact matching.
		jobKey = targetJob.JobKey

		attempt := latestAttempt(targetJob)
		if attempt == nil {
			if currentState != stateWaitingForStart {
				fmt.Fprintf(os.Stderr, "Waiting for job %q to start...\n", targetJob.JobKey)
				currentState = stateWaitingForStart
			}
		} else {
			switch attempt.Status {
			case "finished", "failed", "cancelled":
				return "", fmt.Errorf("job %q completed before tmate session started (status: %s)", targetJob.JobKey, attempt.Status)
			default:
				lines, err := api.CIGetJobAttemptLogs(ctx, token, orgID, attempt.AttemptId)
				if err == nil {
					for _, line := range lines {
						if matches := tmatePattern.FindStringSubmatch(line.Body); matches != nil {
							return matches[1], nil
						}
					}
				}
				if currentState != stateWaitingForLogs {
					fmt.Fprintf(os.Stderr, "Waiting for tmate session in logs...\n")
					currentState = stateWaitingForLogs
				}
			}
		}

		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// execSSH runs an interactive SSH session to the given target (user@host).
func execSSH(target string) error {
	cmd := exec.Command("ssh",
		"-t",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=/dev/null",
		target,
	)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// validStatuses are the user-facing status names accepted by --status.
var validStatuses = []string{"queued", "running", "finished", "failed", "cancelled"}

func validateStatus(s string) error {
	switch s {
	case "queued", "running", "finished", "failed", "cancelled":
		return nil
	default:
		return fmt.Errorf("invalid status %q, valid values: %s", s, strings.Join(validStatuses, ", "))
	}
}

func NewCmdRunList() *cobra.Command {
	var (
		orgID    string
		token    string
		statuses []string
		n        int32
		output   string
		repo     string
		sha      string
		trigger  string
		pr       string
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List CI runs",
		Long:  `List CI runs for your organization.`,
		Example: `  # List runs (defaults to queued and running)
  depot ci run list

  # List failed runs
  depot ci run list --status failed

  # List runs for a repository and commit SHA prefix
  depot ci run list --repo depot/api --sha abc123

  # List failed runs for a pull request
  depot ci run list --repo depot/api --status failed --pr 42

  # List workflow dispatch runs
  depot ci run list --trigger workflow_dispatch

  # List finished and failed runs
  depot ci run list --status finished --status failed

  # List the 5 most recent runs
  depot ci run list -n 5

  # Output as JSON
  depot ci run list --output json`,
		Aliases: []string{"ls"},
		RunE: func(cmd *cobra.Command, args []string) error {
			if n <= 0 {
				return fmt.Errorf("page size (-n) must be greater than 0")
			}

			ctx := cmd.Context()

			if orgID == "" {
				orgID = config.GetCurrentOrganization()
			}

			tokenVal, err := helpers.ResolveTurnReadAuth(ctx, token)
			if err != nil {
				return err
			}
			if tokenVal == "" {
				return fmt.Errorf("missing API token, please run `depot login`")
			}

			for _, s := range statuses {
				if err := validateStatus(s); err != nil {
					return err
				}
			}
			if strings.TrimSpace(pr) != "" && strings.TrimSpace(repo) == "" {
				return fmt.Errorf("--repo is required when --pr is set because pull request numbers are repository-scoped")
			}

			runs, err := ciListRuns(ctx, tokenVal, orgID, api.CIListRunsOptions{
				Statuses:    statuses,
				Limit:       n,
				Repo:        repo,
				Sha:         sha,
				Trigger:     trigger,
				PullRequest: pr,
			})
			if err != nil {
				return fmt.Errorf("failed to list runs: %w", err)
			}

			if output == "json" {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(runs)
			}

			if len(runs) == 0 {
				if len(statuses) == 0 {
					fmt.Println("No queued or active runs found. Use --status to view other runs.")
				} else {
					fmt.Println("No matching runs found.")
				}
				return nil
			}

			fmt.Printf("%-24s %-30s %-12s %-10s %-12s %s\n", "RUN ID", "REPO", "SHA", "STATUS", "TRIGGER", "CREATED")
			fmt.Printf("%-24s %-30s %-12s %-10s %-12s %s\n",
				strings.Repeat("-", 24),
				strings.Repeat("-", 30),
				strings.Repeat("-", 12),
				strings.Repeat("-", 10),
				strings.Repeat("-", 12),
				strings.Repeat("-", 20),
			)

			for _, run := range runs {
				repo := run.Repo
				if len(repo) > 30 {
					repo = repo[:27] + "..."
				}

				sha := run.Sha
				if len(sha) > 12 {
					sha = sha[:12]
				}

				trigger := run.Trigger
				if len(trigger) > 12 {
					trigger = trigger[:9] + "..."
				}

				fmt.Printf("%-24s %-30s %-12s %-10s %-12s %s\n",
					run.RunId,
					repo,
					sha,
					run.Status,
					trigger,
					run.CreatedAt,
				)
			}

			return nil
		},
	}

	cmd.Flags().StringVar(&orgID, "org", "", "Organization ID (required when user is a member of multiple organizations)")
	cmd.Flags().StringVar(&token, "token", "", "Depot API token")
	cmd.Flags().StringSliceVar(&statuses, "status", nil, "Filter by status (repeatable: queued, running, finished, failed, cancelled)")
	cmd.Flags().StringVar(&repo, "repo", "", "Filter by repository (owner/repo)")
	cmd.Flags().StringVar(&sha, "sha", "", "Filter by commit SHA prefix")
	cmd.Flags().StringVar(&trigger, "trigger", "", "Filter by trigger, e.g. push or workflow_dispatch")
	cmd.Flags().StringVar(&pr, "pr", "", "Filter by pull request number (requires --repo)")
	cmd.Flags().Int32VarP(&n, "n", "n", 50, "Number of runs to return")
	cmd.Flags().StringVarP(&output, "output", "o", "", "Output format (json)")

	return cmd
}
