package release

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/spf13/cobra"
)

const releaseService = "/depot.code.v1beta2.ReleaseService/"
const actionPrefix = "RELEASE_ASSET_SHARING_ACTION_"

var errUnsupported = errors.New("release asset sharing is unavailable on this server")

type access struct {
	Public bool   `json:"publicByVersion"`
	Reason string `json:"reason"`
}

func (a access) String() string {
	if a.Reason == "" || a.Reason == "REASON_UNSPECIFIED" {
		return "Unknown"
	}
	if a.Public && strings.HasPrefix(a.Reason, "REASON_PRODUCT_") {
		return "Public by product policy"
	}
	state := "Private"
	if a.Public {
		state = "Public"
	}
	return state + " (" + strings.ToLower(strings.ReplaceAll(strings.TrimPrefix(a.Reason, "REASON_"), "_", " ")) + ")"
}

type sharingFile struct {
	AssetID   string `json:"assetId"`
	Matches   bool   `json:"matches"`
	PublicURL string `json:"publicUrl,omitempty"`
}

type sharing struct {
	ProductID         string        `json:"productId,omitempty"`
	Effective         access        `json:"effective"`
	OnPublication     *access       `json:"onPublication,omitempty"`
	AllowedActions    []string      `json:"allowedActions"`
	MatchingFileCount int           `json:"matchingFileCount"`
	Files             []sharingFile `json:"files"`
	ScopeToken        string        `json:"scopeToken,omitempty"`
}

func (s *sharing) print(out io.Writer) {
	if s == nil {
		fmt.Fprintln(out, "Asset access: Unknown")
		return
	}
	fmt.Fprintf(out, "Asset access: %s (%d matching files)\n", s.Effective, s.MatchingFileCount)
	if s.OnPublication != nil {
		fmt.Fprintln(out, "On publication:", s.OnPublication)
	}
	for _, f := range s.Files {
		if f.PublicURL != "" {
			fmt.Fprintln(out, f.PublicURL)
		}
	}
}

type sharedRelease struct {
	ID           string `json:"id,omitempty"`
	Number       int    `json:"number,omitempty"`
	RepositoryID string `json:"repositoryId"`
	TagName      string `json:"tagName"`
	Title        string `json:"title"`
	Notes        string `json:"notes"`
	Target       string `json:"target,omitempty"`
	Draft        bool   `json:"draft"`
	Prerelease   bool   `json:"prerelease"`
}

type sharingResult struct {
	Release *sharedRelease `json:"release,omitempty"`
	Sharing *sharing       `json:"assetSharing"`
	Preview *sharing       `json:"preview,omitempty"`
}

// The REST node IDs are the identifiers used by ReleaseService.
func (o *options) repositoryID(cmd *cobra.Command) (string, error) {
	if o.base == "" {
		if err := o.prepare(cmd); err != nil {
			return "", err
		}
	}
	if o.repoID != "" {
		return o.repoID, nil
	}
	data, err := o.send(cmd, "GET", "/api/v3"+strings.TrimSuffix(o.resource, "/releases"), "", nil, 0)
	if err != nil {
		return "", err
	}
	var repo struct {
		ID string `json:"node_id"`
	}
	if err := json.Unmarshal(data, &repo); err != nil {
		return "", err
	}
	if repo.ID == "" {
		return "", errUnsupported
	}
	return repo.ID, nil
}

// Use unary Connect JSON so ordinary releases keep their existing REST representation.
func (o *options) rpc(cmd *cobra.Command, method string, input, output any) error {
	b, err := json.Marshal(input)
	if err != nil {
		return err
	}
	data, err := o.send(cmd, "POST", releaseService+method, "application/json", bytes.NewReader(b), int64(len(b)))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, output); err != nil {
		return err
	}
	// ProtoJSON omits empty repeated fields. Keep an array for scripts.
	if result, ok := output.(*sharingResult); ok {
		for _, s := range []*sharing{result.Sharing, result.Preview} {
			if s == nil {
				continue
			}
			if s.Files == nil {
				s.Files = []sharingFile{}
			}
			if s.AllowedActions == nil {
				s.AllowedActions = []string{}
			}
		}
	}
	return nil
}

func (o *options) detail(cmd *cobra.Command, id, tag string) (json.RawMessage, sharingResult, error) {
	var result sharingResult
	data, err := o.do(cmd, "GET", "/"+id, nil, 0)
	if err != nil {
		return nil, result, err
	}
	var row struct {
		Node string `json:"node_id"`
		Tag  string `json:"tag_name"`
	}
	if err := json.Unmarshal(data, &row); err != nil {
		return nil, result, err
	}
	if row.Node == "" {
		return data, result, errUnsupported
	}
	repo, err := o.repositoryID(cmd)
	if err != nil {
		return data, result, err
	}
	err = o.rpc(cmd, "GetRelease", map[string]string{"repositoryId": repo, "releaseId": row.Node}, &result)
	if err != nil {
		return data, result, err
	}
	r := result.Release
	if r == nil || r.ID != row.Node || r.RepositoryID != repo || r.TagName != row.Tag || (tag != "" && tag != r.TagName) {
		return nil, result, fmt.Errorf("release changed, check release view before retrying")
	}
	if result.Sharing == nil {
		return data, result, errUnsupported
	}
	return data, result, nil
}

func (o *options) viewDetail(cmd *cobra.Command, id, tag string) error {
	data, result, err := o.detail(cmd, id, tag)
	if err != nil {
		if data == nil {
			return err
		}
		// Access is optional for view. Never expose a partially decoded result.
		result.Sharing = nil
	}
	if o.output == "json" {
		if result.Sharing == nil {
			return writeJSON(cmd, data)
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		fields["assetSharing"], err = json.Marshal(result.Sharing)
		if err != nil {
			return err
		}
		return writeJSON(cmd, fields)
	}
	if err := printReleases(cmd.OutOrStdout(), data, false); err != nil {
		return err
	}
	result.Sharing.print(cmd.OutOrStdout())
	return nil
}

func (o *options) assets() *cobra.Command {
	cmd := &cobra.Command{Use: "assets", Short: "Manage public access to release assets"}
	cmd.AddCommand(o.setSharing("share", "Publicly share matching release assets"), o.setSharing("unshare", "Stop sharing matching release assets"))
	return cmd
}

func (o *options) setSharing(verb, short string) *cobra.Command {
	var dry bool
	cmd := &cobra.Command{Use: verb + " <tag>", Short: short, Args: cobra.ExactArgs(1),
		Long: short + ". This affects current and future matching files on this draft or prerelease. Product policy can keep files public. The command exits nonzero if the action is unavailable or the release changes.",
		Example: fmt.Sprintf(`  # Preview access without changing it
  depot release assets %[1]s v1.0 --dry-run

  # Apply the change in CI
  depot release assets %[1]s v1.0 --repo depot/cli -o json`, verb),
		RunE: func(cmd *cobra.Command, args []string) error {
			id, err := o.resolve(cmd, args[0])
			if err != nil {
				return err
			}
			_, current, err := o.detail(cmd, id, args[0])
			if err != nil {
				return err
			}
			s := current.Sharing
			if s.ScopeToken == "" || strings.HasPrefix(s.Effective.Reason, "REASON_PRODUCT_") || s.Effective.Reason == "REASON_NO_POLICY" {
				return fmt.Errorf("cannot %s assets for this release (access: %s)", verb, s.Effective)
			}
			input := map[string]any{"repositoryId": current.Release.RepositoryID, "releaseId": current.Release.ID, "action": actionPrefix + strings.ToUpper(verb), "scopeToken": s.ScopeToken, "dryRun": dry}
			var result sharingResult
			if err := o.rpc(cmd, "SetReleaseAssetSharing", input, &result); err != nil {
				return err
			}
			if result.Sharing == nil || dry != (result.Preview != nil) {
				return fmt.Errorf("unexpected sharing response, check release view")
			}
			if o.output == "json" {
				return writeJSON(cmd, result)
			}
			result.Sharing.print(cmd.OutOrStdout())
			if dry {
				cmd.Println("Dry run — proposed access")
				result.Preview.print(cmd.OutOrStdout())
			}
			return nil
		}}
	cmd.Flags().BoolVar(&dry, "dry-run", false, "Preview the change without applying it")
	return cmd
}

func (o *options) createShared(cmd *cobra.Command, r sharedRelease, generate bool, tags notesRange) error {
	repo, err := o.repositoryID(cmd)
	if err != nil {
		return err
	}
	r.RepositoryID = repo
	if generate {
		input := map[string]string{"repositoryId": repo, "tagName": r.TagName, "target": r.Target, "tagPrefix": tags.prefix, "previousTagName": tags.previous}
		var notes struct{ Name, Body string }
		if err := o.rpc(cmd, "GenerateReleaseNotes", input, &notes); err != nil {
			return err
		}
		if r.Title == "" {
			r.Title = notes.Name
		}
		if r.Notes != "" && notes.Body != "" {
			r.Notes += "\n\n"
		}
		r.Notes += notes.Body
	}
	var result sharingResult
	if err := o.rpc(cmd, "CreateReleaseWithSharedAssets", map[string]any{"release": r}, &result); err != nil {
		return err
	}
	if result.Release == nil || result.Sharing == nil {
		return fmt.Errorf("missing sharing details, check release view")
	}
	if o.output == "json" {
		return writeJSON(cmd, result)
	}
	if result.Release.Number > 0 {
		cmd.Printf("Created release %d (%s)\n", result.Release.Number, result.Release.TagName)
	} else {
		cmd.Println("Created release", result.Release.TagName)
	}
	result.Sharing.print(cmd.OutOrStdout())
	return nil
}
