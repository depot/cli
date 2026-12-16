package migrate_test

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/depot/cli/pkg/ci/migrate"
	"github.com/depot/cli/pkg/ci/transform"
)

func TestReadOnlyCopiesRemainWritable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires Unix file permissions")
	}
	for _, dir := range []string{"actions", "workflows"} {
		for _, mode := range []os.FileMode{0444, 0555} {
			t.Run(fmt.Sprintf("%s/%04o", dir, mode), func(t *testing.T) {
				root := t.TempDir()
				srcDir := filepath.Join(root, ".github", dir)
				destDir := filepath.Join(root, ".depot", dir)
				src := filepath.Join(srcDir, "helper.sh")
				dest := filepath.Join(destDir, "helper.sh")
				if err := os.MkdirAll(srcDir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(src, []byte("#!/bin/sh\necho .github/actions/shared\n"), 0644); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(src, mode); err != nil {
					t.Fatal(err)
				}

				for pass := 0; pass < 2; pass++ {
					if dir == "actions" {
						if _, err := migrate.CopyGitHubToDepot(root, []string{dir}, migrate.CopyModeOverwrite); err != nil {
							t.Fatalf("copy pass %d: %v", pass, err)
						}
					} else if _, err := migrate.CopyWorkflowSiblings(srcDir, destDir, nil); err != nil {
						t.Fatalf("copy pass %d: %v", pass, err)
					}
					count, err := transform.RewriteGitHubPathsInDir(destDir, nil)
					if err != nil || count != 1 {
						t.Fatalf("rewrite pass %d: got %d rewrites, error %v", pass, count, err)
					}
					content, err := os.ReadFile(dest)
					if err != nil || string(content) != "#!/bin/sh\necho .depot/actions/shared\n" {
						t.Fatalf("rewritten content %q, error %v", content, err)
					}
					info, err := os.Stat(dest)
					if err != nil {
						t.Fatal(err)
					}
					if info.Mode().Perm() != mode|0200 {
						t.Fatalf("destination mode %04o, want %04o", info.Mode().Perm(), mode|0200)
					}
				}
				info, err := os.Stat(src)
				if err != nil {
					t.Fatal(err)
				}
				if info.Mode().Perm() != mode {
					t.Fatalf("source mode changed to %04o, want %04o", info.Mode().Perm(), mode)
				}
			})
		}
	}
}
