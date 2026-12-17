package mr

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

type imageEdit struct {
	start, end, index int
}

// Goldmark slices destinations directly from the source, including reference
// definitions shared by multiple images. Index by address so identical text
// in code, ordinary links and captions is never replaced by a global search.
func imageEdits(source []byte, selected map[string]int, warnings io.Writer) ([]imageEdit, error) {
	doc := goldmark.DefaultParser().Parse(text.NewReader(source))
	destinations := map[*byte][]byte{}
	err := ast.Walk(doc, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if img, ok := node.(*ast.Image); entering && ok && len(img.Destination) > 0 {
			destinations[&img.Destination[0]] = img.Destination
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return nil, err
	}
	var edits []imageEdit
	for pos := range source {
		raw, ok := destinations[&source[pos]]
		if !ok {
			continue
		}
		dest := string(util.ResolveEntityNames(util.ResolveNumericReferences(util.UnescapePunctuations(raw))))
		u, err := url.Parse(dest)
		if err != nil && strings.Contains(dest, "%") {
			// Markdown permits literal percent signs alongside encoded bytes.
			var escaped strings.Builder
			for i := 0; i < len(dest); i++ {
				if dest[i] == '%' && (i+2 >= len(dest) || !util.IsHexDecimal(dest[i+1]) || !util.IsHexDecimal(dest[i+2])) {
					escaped.WriteString("%25")
				} else {
					escaped.WriteByte(dest[i])
				}
			}
			u, err = url.Parse(escaped.String())
		}
		if err == nil && (u.IsAbs() || u.Host != "" || strings.HasPrefix(dest, "//") || u.Path == "") {
			continue
		}
		if err == nil && filepath.IsLocal(u.Path) {
			if i, ok := selected[filepath.Clean(u.Path)]; ok {
				edits = append(edits, imageEdit{pos, pos + len(raw), i})
				continue
			}
		}
		_, _ = fmt.Fprintf(warnings, "Warning: unresolved image %q, use --attach with a relative screenshot path\n", dest)
	}
	return edits, nil
}

func (o *options) attachScreenshots(cmd *cobra.Command, mr *code.MergeRequest, name, report, body string, paths []string) (string, error) {
	dir := filepath.Dir(report)
	selected := map[string]int{}
	var files []string
	for _, p := range paths {
		if filepath.IsAbs(p) {
			base, err := filepath.Abs(dir)
			if err != nil {
				return "", err
			}
			p, err = filepath.Rel(base, p)
			if err != nil {
				return "", err
			}
		}
		if !filepath.IsLocal(p) {
			return "", fmt.Errorf("--attach %q must be inside the report directory", p)
		}
		p = filepath.Clean(p)
		if _, ok := selected[p]; !ok {
			selected[p] = len(files)
			files = append(files, p)
		}
	}
	edits, err := imageEdits([]byte(body), selected, cmd.ErrOrStderr())
	if err != nil || len(files) == 0 {
		return body, err
	}
	if len(files) > 10 {
		return "", fmt.Errorf("--attach accepts at most 10 screenshots")
	}
	for _, edit := range edits {
		delete(selected, files[edit.index])
	}
	for p := range selected {
		return "", fmt.Errorf("--attach %q does not match an image in the report", p)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	urls, err := o.uploadArtifactFiles(cmd.Context(), mr, name, root, files)
	if err != nil {
		return "", err
	}
	var result strings.Builder
	last := 0
	for _, edit := range edits {
		result.WriteString(body[last:edit.start])
		result.WriteString(urls[edit.index])
		last = edit.end
	}
	result.WriteString(body[last:])
	return result.String(), nil
}
