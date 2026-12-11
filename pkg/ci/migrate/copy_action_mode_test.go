package migrate

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCopyGitHubToDepotPreservesActionScriptMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test requires Unix execute permissions")
	}
	for _, tc := range []struct {
		name string
		mode CopyMode
	}{
		{"new action", CopyModeError},
		{"overwrite previous migration", CopyModeOverwrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			rel := filepath.Join("actions", "sample", "helper.sh")
			src := filepath.Join(root, ".github", rel)
			dest := filepath.Join(root, ".depot", rel)
			if err := os.MkdirAll(filepath.Dir(src), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(src, []byte("#!/bin/sh\nprintf 'hello from the copied helper\\n'\n"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(src, 0755); err != nil {
				t.Fatal(err)
			}
			if tc.mode == CopyModeOverwrite {
				if err := os.MkdirAll(filepath.Dir(dest), 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dest, []byte("old helper\n"), 0644); err != nil {
					t.Fatal(err)
				}
			}

			if _, err := CopyGitHubToDepot(root, []string{"actions"}, tc.mode); err != nil {
				t.Fatalf("copy: %v", err)
			}
			info, err := os.Stat(dest)
			if err != nil {
				t.Fatal(err)
			}
			out, runErr := exec.Command(dest).CombinedOutput()
			if info.Mode().Perm() != 0755 || runErr != nil || strings.TrimSpace(string(out)) != "hello from the copied helper" {
				t.Fatalf("expected an executable 0755 action helper; got mode %04o, execution error %v, output %q", info.Mode().Perm(), runErr, out)
			}
		})
	}
}
