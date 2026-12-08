package dotfiles

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
)

func runDotfiles(reposDir, dstDir string, args ...string) (string, string, error) {
	var stdout, stderr strings.Builder
	d := &Dotfiles{}
	err := d.Run(&stdout, &stderr, append([]string{"-repos", reposDir, "-dst", dstDir}, args...))
	return stdout.String(), stderr.String(), err
}

func TestMergeInstallRecords(t *testing.T) {
	dstDir := t.TempDir()

	// Copy records inside .dir, then replace .dir with a symlink and .rc with a template.
	initial := mergeInstallRecords(dstDir, nil, []InstallRecord{
		{Kind: RecordKindCopy, Repo: "base", Src: "dir/a", Dst: ".dir/a", SHA256: "aaa"},
		{Kind: RecordKindCopy, Repo: "base", Src: "dir/b", Dst: ".dir/b", SHA256: "bbb"},
		{Kind: RecordKindCopy, Repo: "base", Src: "rc", Dst: ".rc", SHA256: "ccc"},
	})

	// Switching .dir to a symlink prunes .dir/a and .dir/b; switching .rc replaces in place.
	updated := mergeInstallRecords(dstDir, initial, []InstallRecord{
		{Kind: RecordKindLink, Repo: "base", Src: "dir", Dst: ".dir", Target: "/repos/base/dir"},
		{Kind: RecordKindTemplate, Repo: "base", Src: "rc.tmpl", Dst: ".rc", SHA256: "ddd"},
	})
	byDst := make(map[string]InstallRecord, len(updated))
	for _, e := range updated {
		byDst[e.Dst] = e
	}
	if len(byDst) != 2 || byDst[".dir"].Kind != RecordKindLink || byDst[".rc"].Kind != RecordKindTemplate || byDst[".rc"].SHA256 != "ddd" {
		t.Fatalf("after copy->link/template merge got %+v", updated)
	}

	// Switching .dir back from a symlink to copied files prunes the ancestor .dir link record.
	backToCopy := mergeInstallRecords(dstDir, updated, []InstallRecord{
		{Kind: RecordKindCopy, Repo: "base", Src: "dir/a", Dst: ".dir/a", SHA256: "eee"},
	})
	for _, e := range backToCopy {
		if e.Dst == ".dir" {
			t.Errorf("ancestor link record .dir should have been pruned, got %+v", backToCopy)
		}
	}
	if len(backToCopy) != 2 {
		t.Errorf("got %d entries (%+v), want 2 (.dir/a and .rc)", len(backToCopy), backToCopy)
	}
}

func TestCleanTrackedCopy(t *testing.T) {
	dstDir := t.TempDir()
	reposDir := t.TempDir()
	base := filepath.Join(reposDir, "base")

	if err := os.CopyFS(base, fstest.MapFS{
		"dotfiles.toml": {Data: []byte(""), Mode: 0o644},
		"oldfile":       {Data: []byte("old\n"), Mode: 0o644},
		"modified":      {Data: []byte("orig\n"), Mode: 0o644},
		"alreadygone":   {Data: []byte("bye\n"), Mode: 0o644},
		"dir/keep":      {Data: []byte("keep\n"), Mode: 0o644},
		"dir/old":       {Data: []byte("old-in-dir\n"), Mode: 0o644},
	}); err != nil {
		t.Fatal(err)
	}

	// Plan must not create install state.
	if _, stderr, err := runDotfiles(reposDir, dstDir, "-copy", "plan"); err != nil {
		t.Fatalf("plan failed: %v\n%s", err, stderr)
	}
	if _, err := os.Stat(filepath.Join(dstDir, installStatePath)); !os.IsNotExist(err) {
		t.Fatalf("plan should not create %s", installStatePath)
	}

	if _, stderr, err := runDotfiles(reposDir, dstDir, "-copy", "install"); err != nil {
		t.Fatalf("copy install failed: %v\n%s", err, stderr)
	}
	// Create an untracked local file inside the copied directory, edit one file,
	// and manually remove another before cleaning.
	if err := os.WriteFile(filepath.Join(dstDir, ".dir", "local"), []byte("local-state\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dstDir, ".modified"), []byte("user-edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dstDir, ".alreadygone")); err != nil {
		t.Fatal(err)
	}

	// Remove files from repo and re-run install (like dotfiles pull does).
	for _, rel := range []string{"oldfile", "modified", "alreadygone", "dir/old"} {
		if err := os.Remove(filepath.Join(base, filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}
	if _, stderr, err := runDotfiles(reposDir, dstDir, "-copy", "install"); err != nil {
		t.Fatalf("second copy install failed: %v\n%s", err, stderr)
	}

	// Running clean WITHOUT -copy must still recognize .dir/keep as active and
	// detect .oldfile and .dir/old as stale, while skipping .modified.
	stdout, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-tracked.copy")
	if err != nil {
		t.Fatalf("clean preview failed: %v\n%s", err, stderr)
	}
	for _, want := range []string{
		"[base] remove copy: .oldfile (from oldfile)",
		"[base] remove copy: .dir/old (from dir/old)",
		"[base] skip copy: .modified (modified since install; use -force to remove)",
		"Dry run: 2 item(s) would be removed",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("preview output missing %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, ".dir/keep") || strings.Contains(stdout, ".dir/local") {
		t.Errorf("preview should not mention active or local files:\n%s", stdout)
	}

	// Apply removes unmodified stale copies, keeps modified/active/local files.
	if _, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-tracked.copy", "-apply"); err != nil {
		t.Fatalf("clean apply failed: %v\n%s", err, stderr)
	}
	for _, gone := range []string{".oldfile", ".dir/old"} {
		if _, err := os.Lstat(filepath.Join(dstDir, filepath.FromSlash(gone))); !os.IsNotExist(err) {
			t.Errorf("%s should have been removed, err=%v", gone, err)
		}
	}
	for _, kept := range []string{".dir/keep", ".dir/local", ".modified"} {
		if _, err := os.Lstat(filepath.Join(dstDir, filepath.FromSlash(kept))); err != nil {
			t.Errorf("%s should still exist: %v", kept, err)
		}
	}

	// -force removes the locally modified stale copy too.
	if _, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-tracked.copy", "-force", "-apply"); err != nil {
		t.Fatalf("clean -force -apply failed: %v\n%s", err, stderr)
	}
	if _, err := os.Lstat(filepath.Join(dstDir, ".modified")); !os.IsNotExist(err) {
		t.Errorf(".modified should have been removed with -force, err=%v", err)
	}

	// Ledger should now only contain .dir/keep (already-deleted .alreadygone pruned too).
	st, _, err := readInstallState(dstDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Entries) != 1 || st.Entries[0].Dst != ".dir/keep" {
		t.Errorf("remaining ledger entries = %+v, want only .dir/keep", st.Entries)
	}
}

func TestCleanTrackedTemplate(t *testing.T) {
	dstDir := t.TempDir()
	reposDir := t.TempDir()
	base := filepath.Join(reposDir, "base")

	// Pre-existing file for an existing = "skip" template must not be claimed.
	if err := os.WriteFile(filepath.Join(dstDir, ".preexisting"), []byte("mine\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := `
[[template]]
src = "a.tmpl"
dst = ".a.conf"

[[template]]
src = "seed.tmpl"
dst = ".seed"
existing = "skip"

[[template]]
src = "pre.tmpl"
dst = ".preexisting"
existing = "skip"
`
	if err := os.CopyFS(base, fstest.MapFS{
		"dotfiles.toml": {Data: []byte(cfg), Mode: 0o644},
		"a.tmpl":        {Data: []byte("hello\n"), Mode: 0o644},
		"seed.tmpl":     {Data: []byte("default\n"), Mode: 0o644},
		"pre.tmpl":      {Data: []byte("ignored\n"), Mode: 0o644},
	}); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := runDotfiles(reposDir, dstDir, "install"); err != nil {
		t.Fatalf("install failed: %v\n%s", err, stderr)
	}
	if err := os.WriteFile(filepath.Join(dstDir, ".seed"), []byte("custom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "dotfiles.toml"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-tracked.template", "-apply")
	if err != nil {
		t.Fatalf("clean -tracked.template -apply failed: %v\n%s", err, stderr)
	}
	if !strings.Contains(stdout, "[base] remove template: .a.conf (from a.tmpl)") {
		t.Errorf("expected .a.conf removal:\n%s", stdout)
	}
	if !strings.Contains(stdout, "[base] skip template: .seed (modified since install; use -force to remove)") {
		t.Errorf("expected .seed skip:\n%s", stdout)
	}
	if strings.Contains(stdout, ".preexisting") {
		t.Errorf("pre-existing skipped file should never be tracked or mentioned:\n%s", stdout)
	}
	if _, err := os.Lstat(filepath.Join(dstDir, ".a.conf")); !os.IsNotExist(err) {
		t.Errorf(".a.conf should have been removed, err=%v", err)
	}
	for _, kept := range []string{".seed", ".preexisting"} {
		if _, err := os.Lstat(filepath.Join(dstDir, kept)); err != nil {
			t.Errorf("%s should still exist: %v", kept, err)
		}
	}
}

func TestCleanTrackedLinkAndDanglingDedup(t *testing.T) {
	dstDir := t.TempDir()
	reposDir := t.TempDir()
	base := filepath.Join(reposDir, "base")

	if err := os.CopyFS(base, fstest.MapFS{
		"dotfiles.toml": {Data: []byte(""), Mode: 0o644},
		"keep":          {Data: []byte("keep\n"), Mode: 0o644},
		"ignored":       {Data: []byte("still-exists\n"), Mode: 0o644},
		"deleted":       {Data: []byte("will-delete\n"), Mode: 0o644},
		"repointed":     {Data: []byte("orig\n"), Mode: 0o644},
	}); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := runDotfiles(reposDir, dstDir, "install"); err != nil {
		t.Fatalf("install failed: %v\n%s", err, stderr)
	}

	// Make "deleted" dangling, ignore "ignored" and "repointed" while their
	// source files still exist, and repoint .repointed to an unrelated target.
	if err := os.Remove(filepath.Join(base, "deleted")); err != nil {
		t.Fatal(err)
	}
	ignoreCfg := "[[ignore]]\nmatch = [\"ignored\", \"repointed\"]\n"
	if err := os.WriteFile(filepath.Join(base, "dotfiles.toml"), []byte(ignoreCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	otherTarget := filepath.Join(t.TempDir(), "custom")
	if err := os.WriteFile(otherTarget, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	repointedDst := filepath.Join(dstDir, ".repointed")
	if err := os.Remove(repointedDst); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(otherTarget, repointedDst); err != nil {
		t.Fatal(err)
	}

	// Untracked dangling symlink: -dangling should still catch it while tracked takes priority.
	if err := os.Symlink(filepath.Join(base, "untracked-gone"), filepath.Join(dstDir, ".untracked")); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, err := runDotfiles(reposDir, dstDir, "clean")
	if err != nil {
		t.Fatalf("clean preview failed: %v\n%s", err, stderr)
	}
	if count := strings.Count(stdout, ".deleted"); count != 1 {
		t.Errorf("expected .deleted once in output (deduped), got %d:\n%s", count, stdout)
	}
	for _, want := range []string{
		"[base] remove symlink: .deleted (from deleted)",
		"[base] remove symlink: .ignored (from ignored)",
		"[base] remove dangling symlink: .untracked",
		"[base] skip symlink: .repointed (target changed to ",
		"Dry run: 3 item(s) would be removed",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output missing %q:\n%s", want, stdout)
		}
	}

	if _, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-apply"); err != nil {
		t.Fatalf("clean -apply failed: %v\n%s", err, stderr)
	}
	for _, gone := range []string{".deleted", ".ignored", ".untracked"} {
		if _, err := os.Lstat(filepath.Join(dstDir, gone)); !os.IsNotExist(err) {
			t.Errorf("%s should have been removed, err=%v", gone, err)
		}
	}
	for _, kept := range []string{".keep", ".repointed"} {
		if _, err := os.Lstat(filepath.Join(dstDir, kept)); err != nil {
			t.Errorf("%s should still exist: %v", kept, err)
		}
	}
}

func TestCleanTrackedGoInstall(t *testing.T) {
	dstDir := t.TempDir()
	reposDir := t.TempDir()
	gobinDir := t.TempDir()
	t.Setenv("GOBIN", gobinDir)

	base := filepath.Join(reposDir, "base")
	if err := os.CopyFS(base, fstest.MapFS{
		"dotfiles.toml":       {Data: []byte("[[go]]\nsrc = \"standalone\"\n"), Mode: 0o644},
		"go.mod":              {Data: []byte("module example.com/testdots\n\ngo 1.24\n"), Mode: 0o644},
		"cmd/keepbin/main.go": {Data: []byte("package main\nfunc main() {}\n"), Mode: 0o644},
		"cmd/lib/lib.go":      {Data: []byte("package lib\n"), Mode: 0o644},
		"standalone/go.mod":   {Data: []byte("module example.com/custom-bin\n\ngo 1.24\n"), Mode: 0o644},
		"standalone/main.go":  {Data: []byte("package main\nfunc main() {}\n"), Mode: 0o644},
	}); err != nil {
		t.Fatal(err)
	}

	if _, stderr, err := runDotfiles(reposDir, dstDir, "install"); err != nil {
		t.Fatalf("install failed: %v\n%s", err, stderr)
	}

	st, existed, err := readInstallState(dstDir)
	if err != nil || !existed {
		t.Fatalf("readInstallState: existed=%v err=%v", existed, err)
	}
	var keepBinPath, customBinPath string
	for _, e := range st.Entries {
		if e.Kind != RecordKindGo {
			continue
		}
		switch e.Src {
		case "cmd/keepbin":
			keepBinPath = e.Dst
		case "standalone":
			customBinPath = e.Dst
		case "cmd/lib":
			t.Errorf("non-main package cmd/lib should not be recorded: %+v", e)
		}
	}
	if keepBinPath == "" || customBinPath == "" {
		t.Fatalf("missing go records in state: %+v", st.Entries)
	}
	if baseName := filepath.Base(customBinPath); baseName != "custom-bin" && baseName != "custom-bin.exe" {
		t.Fatalf("standalone binary = %q, want custom-bin", customBinPath)
	}

	// Remove standalone [[go]] entry: clean should remove custom-bin and keep keepbin.
	if err := os.WriteFile(filepath.Join(base, "dotfiles.toml"), []byte(""), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-tracked.go", "-apply"); err != nil {
		t.Fatalf("clean -tracked.go -apply failed: %v\n%s", err, stderr)
	}
	if _, err := os.Lstat(customBinPath); !os.IsNotExist(err) {
		t.Errorf("custom-bin should have been removed, err=%v", err)
	}
	if _, err := os.Lstat(keepBinPath); err != nil {
		t.Errorf("keepbin should still exist: %v", err)
	}

	// Remove cmd/keepbin too: GOBIN directory itself must NOT be pruned when empty.
	if err := os.RemoveAll(filepath.Join(base, "cmd", "keepbin")); err != nil {
		t.Fatal(err)
	}
	if _, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-tracked.go", "-apply"); err != nil {
		t.Fatalf("second clean -tracked.go -apply failed: %v\n%s", err, stderr)
	}
	if _, err := os.Lstat(keepBinPath); !os.IsNotExist(err) {
		t.Errorf("keepbin should have been removed, err=%v", err)
	}
	if info, err := os.Stat(gobinDir); err != nil || !info.IsDir() {
		t.Errorf("GOBIN directory should not be pruned when empty: info=%v err=%v", info, err)
	}
}

func TestCleanTrackedSafetyAndCrossRepo(t *testing.T) {
	t.Run("moving file to another repo does not clean when filtering old repo", func(t *testing.T) {
		dstDir := t.TempDir()
		reposDir := t.TempDir()
		if err := os.CopyFS(filepath.Join(reposDir, "a"), fstest.MapFS{
			"dotfiles.toml": {Data: []byte(""), Mode: 0o644},
			"shared":        {Data: []byte("v1\n"), Mode: 0o644},
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(filepath.Join(reposDir, "b"), fstest.MapFS{
			"dotfiles.toml": {Data: []byte(""), Mode: 0o644},
		}); err != nil {
			t.Fatal(err)
		}

		if _, stderr, err := runDotfiles(reposDir, dstDir, "-copy", "install"); err != nil {
			t.Fatalf("install: %v\n%s", err, stderr)
		}
		if err := os.Rename(filepath.Join(reposDir, "a", "shared"), filepath.Join(reposDir, "b", "shared")); err != nil {
			t.Fatal(err)
		}

		stdout, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-tracked.copy", "-apply", "a")
		if err != nil {
			t.Fatalf("clean a: %v\n%s", err, stderr)
		}
		if stdout != "" {
			t.Errorf("expected no removals when file moved to repo b, got:\n%s", stdout)
		}
		if _, err := os.Stat(filepath.Join(dstDir, ".shared")); err != nil {
			t.Errorf(".shared should not have been removed: %v", err)
		}
	})

	t.Run("broken repo config aborts tracked clean safely", func(t *testing.T) {
		dstDir := t.TempDir()
		reposDir := t.TempDir()
		if err := os.CopyFS(filepath.Join(reposDir, "a"), fstest.MapFS{
			"dotfiles.toml": {Data: []byte(""), Mode: 0o644},
			"fa":            {Data: []byte("a\n"), Mode: 0o644},
		}); err != nil {
			t.Fatal(err)
		}
		if _, stderr, err := runDotfiles(reposDir, dstDir, "-copy", "install"); err != nil {
			t.Fatalf("install: %v\n%s", err, stderr)
		}
		if err := os.WriteFile(filepath.Join(reposDir, "a", "dotfiles.toml"), []byte("unknown_key = 1\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		_, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-tracked", "-apply")
		if err == nil {
			t.Fatalf("expected error on broken dotfiles.toml")
		}
		if !strings.Contains(stderr, "skipping tracked clean") {
			t.Errorf("expected skip notice on stderr:\n%s", stderr)
		}
		if _, err := os.Stat(filepath.Join(dstDir, ".fa")); err != nil {
			t.Errorf(".fa should not have been deleted when repo failed to load: %v", err)
		}
	})

	t.Run("missing repos dir skips tracked clean safely", func(t *testing.T) {
		dstDir := t.TempDir()
		reposDir := t.TempDir()
		if err := os.CopyFS(filepath.Join(reposDir, "base"), fstest.MapFS{
			"dotfiles.toml": {Data: []byte(""), Mode: 0o644},
			"keep":          {Data: []byte("keep\n"), Mode: 0o644},
		}); err != nil {
			t.Fatal(err)
		}
		if _, stderr, err := runDotfiles(reposDir, dstDir, "-copy", "install"); err != nil {
			t.Fatalf("install: %v\n%s", err, stderr)
		}

		missingRepos := filepath.Join(t.TempDir(), "does-not-exist")
		_, stderr, err := runDotfiles(missingRepos, dstDir, "clean", "-tracked", "-apply")
		if err != nil {
			t.Fatalf("clean with missing repos: %v\n%s", err, stderr)
		}
		if !strings.Contains(stderr, "skipping tracked clean: no repositories found") {
			t.Errorf("expected skip notice on stderr:\n%s", stderr)
		}
		if _, err := os.Stat(filepath.Join(dstDir, ".keep")); err != nil {
			t.Errorf(".keep should not have been deleted when repos dir is missing: %v", err)
		}
	})

	t.Run("never deletes through a symlinked parent pointing into repos", func(t *testing.T) {
		dstDir := t.TempDir()
		reposDir := t.TempDir()
		repoFile := filepath.Join(reposDir, "base", "dir", "precious")
		if err := os.CopyFS(filepath.Join(reposDir, "base"), fstest.MapFS{
			"dotfiles.toml": {Data: []byte("[[ignore]]\nmatch = [\"dir\"]\n"), Mode: 0o644},
			"dir/precious":  {Data: []byte("precious\n"), Mode: 0o644},
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(reposDir, "base", "dir"), filepath.Join(dstDir, ".dir")); err != nil {
			t.Fatal(err)
		}
		if err := writeInstallState(dstDir, installState{
			Entries: []InstallRecord{{
				Kind:   RecordKindCopy,
				Repo:   "base",
				Src:    "dir/precious",
				Dst:    ".dir/precious",
				SHA256: sha256Hex([]byte("precious\n")),
			}},
		}); err != nil {
			t.Fatal(err)
		}

		if _, stderr, err := runDotfiles(reposDir, dstDir, "clean", "-tracked.copy", "-force", "-apply"); err != nil {
			t.Fatalf("clean: %v\n%s", err, stderr)
		}
		if _, err := os.Stat(repoFile); err != nil {
			t.Fatalf("repo file must NEVER be deleted through symlinked parent: %v", err)
		}
	})

	t.Run("-repository only cleans tracked entries of loaded repos", func(t *testing.T) {
		dstDir := t.TempDir()
		reposDir := t.TempDir()
		repoA := filepath.Join(reposDir, "a")
		repoB := filepath.Join(reposDir, "b")
		if err := os.CopyFS(repoA, fstest.MapFS{
			"dotfiles.toml": {Data: []byte(""), Mode: 0o644},
			"keep-a":        {Data: []byte("a\n"), Mode: 0o644},
			"stale-a":       {Data: []byte("old-a\n"), Mode: 0o644},
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.CopyFS(repoB, fstest.MapFS{
			"dotfiles.toml": {Data: []byte(""), Mode: 0o644},
			"keep-b":        {Data: []byte("b\n"), Mode: 0o644},
		}); err != nil {
			t.Fatal(err)
		}
		if _, stderr, err := runDotfiles(reposDir, dstDir, "-copy", "install"); err != nil {
			t.Fatalf("install: %v\n%s", err, stderr)
		}
		if err := os.Remove(filepath.Join(repoA, "stale-a")); err != nil {
			t.Fatal(err)
		}

		stdout, stderr, err := runDotfiles(reposDir, dstDir, "-repository", repoA, "clean", "-tracked.copy", "-apply")
		if err != nil {
			t.Fatalf("clean with -repository: %v\n%s", err, stderr)
		}
		if !strings.Contains(stdout, "[a] remove copy: .stale-a") {
			t.Errorf("expected .stale-a removal:\n%s", stdout)
		}
		if _, err := os.Lstat(filepath.Join(dstDir, ".stale-a")); !os.IsNotExist(err) {
			t.Errorf(".stale-a should have been removed, err=%v", err)
		}
		for _, kept := range []string{".keep-a", ".keep-b"} {
			if _, err := os.Stat(filepath.Join(dstDir, kept)); err != nil {
				t.Errorf("%s should not have been deleted: %v", kept, err)
			}
		}
	})
}
