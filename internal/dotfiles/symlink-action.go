package dotfiles

import (
	"fmt"
	"os"
	"path/filepath"
)

type SymlinkAction struct {
	SrcRoot   string
	Src       string
	DstRoot   string
	Dst       string
	Force     bool
	installed []InstallRecord
}

func (s *SymlinkAction) InstalledRecords() []InstallRecord {
	return s.installed
}

func (s *SymlinkAction) DstAbsolutePath() string {
	return filepath.Join(s.DstRoot, s.Dst)
}

func (s *SymlinkAction) SrcAbsolutePath() string {
	return filepath.Join(s.SrcRoot, s.Src)
}

func (s *SymlinkAction) Paths() []string {
	return []string{filepath.Join(s.SrcRoot, s.Src), s.DstAbsolutePath()}
}

func (s *SymlinkAction) String() string {
	return fmt.Sprintf("[%s] symlink: %s -> %s", filepath.Base(s.SrcRoot), s.Src, s.Dst)
}

func (s *SymlinkAction) Run() error {
	s.installed = nil
	fullSrc := filepath.Join(s.SrcRoot, s.Src)
	fullDst := filepath.Join(s.DstRoot, s.Dst)

	absSrc, err := filepath.Abs(fullSrc)
	if err != nil {
		return err
	}

	record := func() {
		s.installed = []InstallRecord{{
			Kind:   RecordKindLink,
			Repo:   filepath.Base(s.SrcRoot),
			Src:    filepath.ToSlash(filepath.Clean(s.Src)),
			Dst:    filepath.ToSlash(filepath.Clean(s.Dst)),
			Target: absSrc,
		}}
	}

	dstDir := filepath.Dir(fullDst)
	if _, err := os.Stat(dstDir); os.IsNotExist(err) {
		if err := os.MkdirAll(dstDir, 0o755); err != nil {
			return err
		}
	}

	if info, err := os.Lstat(fullDst); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(fullDst)
			if err == nil && target == absSrc {
				// already correctly linked
				record()
				return nil
			}
		}

		if !s.Force {
			return fmt.Errorf("target exists: %s", fullDst)
		}

		if err := os.RemoveAll(fullDst); err != nil {
			return err
		}
	}

	if err := os.Symlink(absSrc, fullDst); err != nil {
		return err
	}
	record()
	return nil
}
