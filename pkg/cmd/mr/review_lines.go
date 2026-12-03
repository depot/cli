package mr

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	code "github.com/depot/cli/pkg/proto/depot/code/v1beta2"
	"github.com/spf13/cobra"
)

// maxLineComments is the most line comments the API takes with one review.
const maxLineComments = 100

// lineComment is one entry of the --line-comments file: the lines of the diff it is on and what it says.
type lineComment struct {
	Path string `json:"path"`
	Side string `json:"side"`
	Line uint32 `json:"line"`
	// StartLine is a pointer so a missing one (the comment is on one line) differs from a zero, which is refused.
	StartLine *uint32 `json:"startLine"`
	Body      string  `json:"body"`
}

const lineCommentsHelp = `--line-comments names a JSON file ("-" reads standard input) holding a list of up to 100 comments, each
{"path": "<file>", "line": <last line>, "body": "<text>"} with optional "startLine" for a range and "side": "old"
for a line the change removes (default "new"). They are written with the review in one call, or not at all.
Line numbers are those of the diff you read, so --line-comments needs --expected-head-oid and --expected-base-oid:
the headOid and stored baseOid that depot mr view --json prints. If either has moved, the review is refused and nothing is written.`

// readLineComments reads and checks the --line-comments file. Anchors get their commits when the review is sent.
func readLineComments(cmd *cobra.Command, file string) ([]lineComment, error) {
	var data []byte
	var err error
	if file == "-" {
		data, err = io.ReadAll(cmd.InOrStdin())
	} else {
		data, err = os.ReadFile(file)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read --line-comments %q: %w", file, err)
	}
	var comments []lineComment
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&comments); err != nil {
		return nil, fmt.Errorf("--line-comments %q is not a JSON list of comments: %w", file, err)
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, fmt.Errorf("--line-comments %q holds more than one JSON value; put every comment in one list", file)
	}
	if len(comments) == 0 || len(comments) > maxLineComments {
		return nil, fmt.Errorf("--line-comments takes 1 to %d comments, not %d", maxLineComments, len(comments))
	}
	for i := range comments {
		c := &comments[i]
		if c.StartLine == nil {
			c.StartLine = &c.Line
		}
		switch {
		case c.Path == "" || strings.ContainsRune(c.Path, 0) || !utf8.ValidString(c.Path) || utf8.RuneCountInString(c.Path) > 1024:
			err = fmt.Errorf("path must be a nonempty UTF-8 path of at most 1024 characters without NUL")
		case c.Side != "" && c.Side != "new" && c.Side != "old":
			err = fmt.Errorf(`side must be "old" or "new"`)
		case c.Line == 0 || *c.StartLine == 0 || *c.StartLine > c.Line:
			err = fmt.Errorf("line and startLine must be 1 or later and startLine must not come after line")
		case strings.TrimSpace(c.Body) == "":
			err = fmt.Errorf("body must not be blank")
		}
		if err != nil {
			return nil, fmt.Errorf("--line-comments entry %d: %w", i+1, err)
		}
	}
	return comments, nil
}

// reviewLineComments anchors the comments to the commits the review is sent for.
func reviewLineComments(comments []lineComment, head, base string) []*code.ReviewLineComment {
	var out []*code.ReviewLineComment
	for _, c := range comments {
		side := code.MergeRequestCommentAnchor_SIDE_NEW
		if c.Side == "old" {
			side = code.MergeRequestCommentAnchor_SIDE_OLD
		}
		out = append(out, &code.ReviewLineComment{Body: c.Body, Anchor: &code.MergeRequestCommentAnchor{
			BaseOid: base, HeadOid: head, Path: c.Path, Side: side, StartLine: *c.StartLine, EndLine: c.Line,
		}})
	}
	return out
}
