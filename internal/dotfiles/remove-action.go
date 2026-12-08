package dotfiles

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// RemoveAction deletes a single orphaned symlink or regular file and, unless
// NoPrune is set or DstRoot is empty, prunes any empty parent directories left
// behind up to (but not including) DstRoot.
type RemoveAction struct {
	Repo    string
	DstRoot string
	Dst     string // normalized relative path from DstRoot, or an absolute path
	Kind    string // e.g. "symlink", "copy", "template", "go binary", "dangling symlink"
	Note    string // optional parenthetical context
	NoPrune bool   // do not prune empty parent directories
}

func (a *RemoveAction) DstAbsolutePath() string {
	if a.DstRoot == "" || filepath.IsAbs(a.Dst) {
		return filepath.Clean(a.Dst)
	}
	return filepath.Join(a.DstRoot, filepath.FromSlash(a.Dst))
}

func (a *RemoveAction) String() string {
	desc := fmt.Sprintf("[%s] remove %s: %s", a.Repo, a.Kind, a.Dst)
	if a.Note != "" {
		desc += fmt.Sprintf(" (%s)", a.Note)
	}
	return desc
}

func (a *RemoveAction) Run() error {
	fullDst := a.DstAbsolutePath()
	err := os.Remove(fullDst)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !a.NoPrune && a.DstRoot != "" {
		pruneEmptyParents(a.DstRoot, filepath.Dir(fullDst))
	}
	return nil
}

// pruneEmptyParents removes empty directories starting at dir and walking
// upward toward dstRoot, stopping before dstRoot or at the first non-empty,
// non-real (symlinked), or unremovable directory.
func pruneEmptyParents(dstRoot, dir string) {
	root := filepath.Clean(dstRoot)
	cur := filepath.Clean(dir)
	for cur != root && cur != "." && cur != string(filepath.Separator) {
		rel, err := filepath.Rel(root, cur)
		if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return
		}
		info, err := os.Lstat(cur)
		if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			return
		}
		entries, err := os.ReadDir(cur)
		if err != nil || len(entries) > 0 {
			return
		}
		if err := os.Remove(cur); err != nil {
			return
		}
		next := filepath.Dir(cur)
		if next == cur {
			return
		}
		cur = next
	}
}
