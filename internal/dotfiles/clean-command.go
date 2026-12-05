package dotfiles

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// CleanCommand runs dotfiles clean: it finds and removes stale dotfile
// artifacts (currently dangling symlinks pointing into -repos). By default it
// only previews changes; -apply deletes files and prunes empty parent dirs.
func (d *Dotfiles) CleanCommand(args []string) error {
	fs := flag.NewFlagSet("dotfiles clean", flag.ContinueOnError)
	fs.SetOutput(d.Stderr)
	applyFlag := fs.Bool("apply", false, "delete matched files (preview by default)")
	danglingFlag := fs.Bool("dangling", false, "clean dangling symlinks pointing into -repos (enabled by default when no target flag is set)")
	danglingDepthFlag := fs.Int("dangling.depth", 3, "maximum depth under -dst to walk without crossing filesystems (0 = known parent dirs only)")
	fs.Usage = func() {
		fmt.Fprintf(d.Stderr, "Usage: dotfiles clean [-apply] [-dangling] [-dangling.depth N] [repo...]\n\n")
		fmt.Fprintf(d.Stderr, "Find and remove stale dotfile artifacts. When no target flag is given,\n")
		fmt.Fprintf(d.Stderr, "all default targets (-dangling) are checked. Previews changes by default;\n")
		fmt.Fprintf(d.Stderr, "pass -apply to delete.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *danglingDepthFlag < 0 {
		return fmt.Errorf("clean: -dangling.depth must be >= 0")
	}

	apply := *applyFlag && !d.DryRun
	repoFilter := fs.Args()

	// If no target flag is explicitly given, run all default targets.
	runDangling := *danglingFlag || !*danglingFlag

	knownDirs := map[string]bool{filepath.Clean(d.DstPath): true}
	for _, r := range d.loadRepos(allParts, WithForce(d.Force), WithOverwriteSkipped(d.OverwriteSkipped), WithCopy(d.Copy)) {
		actions, err := r.Sync()
		if err != nil {
			continue
		}
		for _, a := range actions {
			if t, ok := a.(Targeter); ok {
				if dst := t.DstAbsolutePath(); dst != "" {
					knownDirs[filepath.Dir(dst)] = true
				}
			}
		}
	}

	var removeCount int
	if runDangling {
		for _, act := range d.findDanglingSymlinks(knownDirs, repoFilter, *danglingDepthFlag) {
			fmt.Fprintln(d.Stdout, act.String())
			removeCount++
			if apply {
				if err := act.Run(); err != nil {
					d.fail(fmt.Errorf("%s: %w", act.String(), err))
				}
			}
		}
	}

	if !apply && removeCount > 0 {
		fmt.Fprintf(d.Stdout, "Dry run: %d item(s) would be removed. Re-run with -apply to delete.\n", removeCount)
	}

	return nil
}

// findDanglingSymlinks walks d.DstPath up to maxDepth levels (without crossing
// filesystems or following symlinked directories) plus any deeper directories
// in knownDirs, looking for dangling symlinks whose target lies inside
// d.ReposPath.
func (d *Dotfiles) findDanglingSymlinks(knownDirs map[string]bool, repoFilter []string, maxDepth int) []*RemoveAction {
	reposRoot, err := filepath.Abs(d.ReposPath)
	if err != nil {
		return nil
	}

	dirs := collectDanglingScanDirs(d.DstPath, reposRoot, knownDirs, maxDepth)
	seen := make(map[string]bool)

	var actions []*RemoveAction
	for _, dir := range dirs {
		if d.Verbose {
			fmt.Fprintf(d.Stdout, "scanning for dangling symlinks: %s\n", dir)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.Type()&fs.ModeSymlink == 0 {
				continue
			}
			fullPath := filepath.Join(dir, entry.Name())
			relDst, err := filepath.Rel(d.DstPath, fullPath)
			if err != nil {
				continue
			}
			normDst := filepath.ToSlash(filepath.Clean(relDst))
			if seen[normDst] {
				continue
			}

			target, err := os.Readlink(fullPath)
			if err != nil {
				continue
			}
			absTarget := target
			if !filepath.IsAbs(absTarget) {
				absTarget = filepath.Clean(filepath.Join(dir, target))
			}

			relTarget, err := filepath.Rel(reposRoot, absTarget)
			if err != nil || relTarget == "." || relTarget == ".." || strings.HasPrefix(relTarget, ".."+string(filepath.Separator)) {
				continue
			}
			repoName, _, hasSub := strings.Cut(relTarget, string(filepath.Separator))
			if !hasSub || repoName == "" {
				continue
			}
			if len(repoFilter) > 0 && !slices.Contains(repoFilter, repoName) {
				continue
			}

			if _, err := os.Stat(fullPath); !errors.Is(err, fs.ErrNotExist) {
				continue
			}

			seen[normDst] = true
			actions = append(actions, &RemoveAction{
				Repo:    repoName,
				DstRoot: d.DstPath,
				Dst:     normDst,
				Kind:    "dangling symlink",
				Note:    fmt.Sprintf("target: %s", target),
			})
		}
	}
	return actions
}

// collectDanglingScanDirs returns the sorted list of directories to scan for
// dangling symlinks: knownDirs plus all directories discovered by walking
// dstRoot up to maxDepth entry levels without crossing filesystems, following
// symlinked directories, or descending into reposRoot or .git.
func collectDanglingScanDirs(dstRoot, reposRoot string, knownDirs map[string]bool, maxDepth int) []string {
	dirs := make(map[string]bool, len(knownDirs))
	for dir := range knownDirs {
		dirs[filepath.Clean(dir)] = true
	}

	if maxDepth > 0 {
		cleanDst := filepath.Clean(dstRoot)
		cleanRepos := filepath.Clean(reposRoot)
		var rootDev uint64
		var hasRootDev bool
		if info, err := os.Lstat(cleanDst); err == nil {
			rootDev, hasRootDev = fileDevice(info)
		}

		var walk func(dir string, dirDepth int)
		walk = func(dir string, dirDepth int) {
			dirs[dir] = true
			if dirDepth >= maxDepth-1 {
				return
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				return
			}
			for _, entry := range entries {
				if entry.Type()&fs.ModeSymlink != 0 || !entry.IsDir() {
					continue
				}
				if entry.Name() == ".git" {
					continue
				}
				sub := filepath.Join(dir, entry.Name())
				absSub, err := filepath.Abs(sub)
				if err == nil && absSub == cleanRepos {
					continue
				}
				info, err := os.Lstat(sub)
				if err != nil {
					continue
				}
				if hasRootDev {
					if subDev, ok := fileDevice(info); ok && subDev != rootDev {
						continue
					}
				}
				walk(sub, dirDepth+1)
			}
		}
		walk(cleanDst, 0)
	}

	return slices.Sorted(maps.Keys(dirs))
}
