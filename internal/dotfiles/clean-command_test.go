package dotfiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func TestCleanCommand(t *testing.T) {
	setup := func(t *testing.T) (reposDir, dstDir string) {
		t.Helper()
		dstDir = t.TempDir()
		outside := t.TempDir()
		// Place reposDir inside dstDir (like ~/src/dotfiles inside ~) to verify it is skipped.
		reposDir = filepath.Join(dstDir, "src", "dotfiles")
		base := filepath.Join(reposDir, "base")

		if err := os.CopyFS(base, fstest.MapFS{
			"dotfiles.toml": {Data: []byte(""), Mode: 0o644},
			"keep":          {Data: []byte("keep\n"), Mode: 0o644},
		}); err != nil {
			t.Fatal(err)
		}

		links := map[string]string{
			".keep":                     filepath.Join(base, "keep"),
			".gone":                     filepath.Join(base, "gone"),
			".old-repo":                 filepath.Join(reposDir, "deleted", "rc"),
			".outside":                  filepath.Join(outside, "missing"),
			".config/old-app/conf":      filepath.Join(base, "old-conf"),
			".config/old-app/sub/deep":  filepath.Join(base, "deep-conf"),
			".git/link":                 filepath.Join(base, "git-link"),
			"src/dotfiles/in-repos":     filepath.Join(base, "repo-link"),
		}
		for rel, target := range links {
			full := filepath.Join(dstDir, filepath.FromSlash(rel))
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, full); err != nil {
				t.Fatal(err)
			}
		}
		return reposDir, dstDir
	}

	run := func(reposDir, dstDir string, args ...string) (string, string, error) {
		var stdout, stderr strings.Builder
		d := &Dotfiles{}
		err := d.Run(&stdout, &stderr, append([]string{"-repos", reposDir, "-dst", dstDir}, args...))
		return stdout.String(), stderr.String(), err
	}

	// Table of preview / filtering / depth cases against a shared fixture.
	reposDir, dstDir := setup(t)
	tests := []struct {
		name        string
		args        []string
		wantContain []string
		wantAbsent  []string
	}{
		{
			name: "default depth 3 preview",
			args: []string{"clean"},
			wantContain: []string{
				"[base] remove dangling symlink: .gone",
				"[deleted] remove dangling symlink: .old-repo",
				"[base] remove dangling symlink: .config/old-app/conf",
				"Dry run: 3 item(s) would be removed",
			},
			wantAbsent: []string{".keep", ".outside", ".config/old-app/sub/deep", ".git/link", "in-repos"},
		},
		{
			name:        "depth 1",
			args:        []string{"clean", "-dangling.depth", "1"},
			wantContain: []string{"[base] remove dangling symlink: .gone", "[deleted] remove dangling symlink: .old-repo"},
			wantAbsent:  []string{".config/old-app/conf", ".config/old-app/sub/deep"},
		},
		{
			name:        "depth 4",
			args:        []string{"clean", "-dangling.depth", "4"},
			wantContain: []string{".config/old-app/conf", ".config/old-app/sub/deep"},
		},
		{
			name:        "repo filter",
			args:        []string{"clean", "deleted"},
			wantContain: []string{"[deleted] remove dangling symlink: .old-repo"},
			wantAbsent:  []string{".gone", ".config/old-app/conf"},
		},
		{
			name:        "verbose prints scanned dirs",
			args:        []string{"-v", "clean"},
			wantContain: []string{"scanning for dangling symlinks: " + dstDir},
		},
		{
			name:        "global dry-run overrides apply",
			args:        []string{"-dry-run", "clean", "-apply"},
			wantContain: []string{"Dry run: 3 item(s) would be removed"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, err := run(reposDir, dstDir, tc.args...)
			if err != nil {
				t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
			}
			for _, s := range tc.wantContain {
				if !strings.Contains(stdout, s) {
					t.Errorf("output missing %q:\n%s", s, stdout)
				}
			}
			for _, s := range tc.wantAbsent {
				if strings.Contains(stdout, s) {
					t.Errorf("output should not contain %q:\n%s", s, stdout)
				}
			}
			// Preview cases must not delete anything.
			if _, err := os.Lstat(filepath.Join(dstDir, ".gone")); err != nil {
				t.Fatalf("preview deleted .gone: %v", err)
			}
		})
	}

	t.Run("apply removes dangling symlinks and prunes empty dirs", func(t *testing.T) {
		reposDir, dstDir := setup(t)
		if _, stderr, err := run(reposDir, dstDir, "clean", "-dangling.depth", "4", "-apply"); err != nil {
			t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
		}
		for _, removed := range []string{".gone", ".old-repo", ".config"} {
			if _, err := os.Lstat(filepath.Join(dstDir, removed)); !os.IsNotExist(err) {
				t.Errorf("%s should have been removed, err=%v", removed, err)
			}
		}
		for _, kept := range []string{".keep", ".outside"} {
			if _, err := os.Lstat(filepath.Join(dstDir, kept)); err != nil {
				t.Errorf("%s should still exist: %v", kept, err)
			}
		}
	})

	t.Run("works when all repos are deleted", func(t *testing.T) {
		reposDir, dstDir := t.TempDir(), t.TempDir()
		if err := os.Symlink(filepath.Join(reposDir, "old", "rc"), filepath.Join(dstDir, ".old")); err != nil {
			t.Fatal(err)
		}
		if _, stderr, err := run(reposDir, dstDir, "clean", "-apply"); err != nil {
			t.Fatalf("unexpected error: %v\nstderr: %s", err, stderr)
		}
		if _, err := os.Lstat(filepath.Join(dstDir, ".old")); !os.IsNotExist(err) {
			t.Errorf(".old should have been removed")
		}
	})
}
