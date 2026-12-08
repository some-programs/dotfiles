package dotfiles

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// CleanCommand runs dotfiles clean: it finds and removes stale dotfile
// artifacts (dangling symlinks pointing into -repos and stale tracked
// artifacts recorded by dotfiles install). By default it only previews
// changes; -apply deletes files and prunes empty parent dirs.
func (d *Dotfiles) CleanCommand(args []string) error {
	fs := flag.NewFlagSet("dotfiles clean", flag.ContinueOnError)
	fs.SetOutput(d.Stderr)
	applyFlag := fs.Bool("apply", false, "delete matched files, or update install state with -forget (preview by default)")
	forceFlag := fs.Bool("force", false, "remove modified tracked files as well (also enabled by global -f)")
	forgetFlag := fs.Bool("forget", false, "remove matched entries from install state without deleting files")
	danglingFlag := fs.Bool("dangling", false, "clean dangling symlinks pointing into -repos")
	danglingDepthFlag := fs.Int("dangling.depth", 3, "maximum depth under -dst to walk without crossing filesystems (0 = known parent dirs only)")
	trackedFlag := fs.Bool("tracked", false, "clean all stale tracked artifacts (copy, link, template, go)")
	trackedCopyFlag := fs.Bool("tracked.copy", false, "clean stale tracked copied files")
	trackedLinkFlag := fs.Bool("tracked.link", false, "clean stale tracked symlinks")
	trackedTemplateFlag := fs.Bool("tracked.template", false, "clean stale tracked templates")
	trackedGoFlag := fs.Bool("tracked.go", false, "clean stale tracked go binaries")
	fs.Usage = func() {
		fmt.Fprintf(d.Stderr, "Usage: dotfiles clean [-apply] [-force] [-forget] [-dangling] [-dangling.depth N] [-tracked] [-tracked.<kind>] [repo|path...]\n\n")
		fmt.Fprintf(d.Stderr, "Find and remove stale dotfile artifacts. When no target flag is given,\n")
		fmt.Fprintf(d.Stderr, "all default targets (-dangling and -tracked) are checked. Previews changes\n")
		fmt.Fprintf(d.Stderr, "by default; pass -apply to delete.\n")
		fmt.Fprintf(d.Stderr, "With -forget, removes matched entries from install state without deleting\n")
		fmt.Fprintf(d.Stderr, "files on disk; positional arguments may be repository names or paths.\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *danglingDepthFlag < 0 {
		return fmt.Errorf("clean: -dangling.depth must be >= 0")
	}
	if *forgetFlag && *danglingFlag {
		return fmt.Errorf("clean: -forget cannot be combined with -dangling")
	}

	apply := *applyFlag && !d.DryRun
	force := *forceFlag || d.Force
	posArgs := fs.Args()

	// If no target flag is explicitly given, run all default targets.
	anyTarget := *danglingFlag || *trackedFlag || *trackedCopyFlag || *trackedLinkFlag || *trackedTemplateFlag || *trackedGoFlag
	runDangling := !*forgetFlag && (!anyTarget || *danglingFlag)
	runCopy := !anyTarget || *trackedFlag || *trackedCopyFlag
	runLink := !anyTarget || *trackedFlag || *trackedLinkFlag
	runTemplate := !anyTarget || *trackedFlag || *trackedTemplateFlag
	runGo := !anyTarget || *trackedFlag || *trackedGoFlag
	runTracked := runCopy || runLink || runTemplate || runGo

	if *forgetFlag {
		enabledKinds := map[RecordKind]bool{
			RecordKindCopy:     runCopy,
			RecordKindLink:     runLink,
			RecordKindTemplate: runTemplate,
			RecordKindGo:       runGo,
		}
		return d.cleanForget(apply, enabledKinds, posArgs)
	}

	repoFilter := posArgs

	errsBefore := len(d.runErrors)
	repos := d.loadRepos(allParts, WithForce(d.Force), WithOverwriteSkipped(d.OverwriteSkipped), WithCopy(d.Copy))
	repoLoadFailed := len(d.runErrors) > errsBefore

	targets, syncFailed := d.collectLiveTargets(repos)
	repoLoadFailed = repoLoadFailed || syncFailed

	var (
		st           installState
		stateExisted bool
	)
	if runTracked || apply {
		var err error
		st, stateExisted, err = readInstallState(d.DstPath)
		if err != nil {
			d.fail(fmt.Errorf("read install state: %w", err))
			runTracked = false
			stateExisted = false
		}
	}

	var (
		removeCount int
		seenDst     = make(map[string]bool)
		prunedKeys  = make(map[string]bool)
	)

	if runTracked && stateExisted && len(st.Entries) > 0 {
		if repoLoadFailed {
			fmt.Fprintf(d.Stderr, "skipping tracked clean: one or more repositories failed to load\n")
		} else if len(repos) == 0 {
			fmt.Fprintf(d.Stderr, "skipping tracked clean: no repositories found\n")
		} else {
			enabledKinds := map[RecordKind]bool{
				RecordKindCopy:     runCopy,
				RecordKindLink:     runLink,
				RecordKindTemplate: runTemplate,
				RecordKindGo:       runGo,
			}

			// When -repository selects a subset of repositories, only evaluate
			// tracked entries belonging to the loaded repositories so unselected
			// repositories are never treated as stale.
			var loadedRepos map[string]bool
			if d.RepoList != "" {
				loadedRepos = make(map[string]bool, len(repos))
				for _, r := range repos {
					loadedRepos[filepath.Base(r.srcRoot)] = true
				}
			}

			includeRepo := func(repo string) bool {
				return (loadedRepos == nil || loadedRepos[repo]) &&
					(len(repoFilter) == 0 || slices.Contains(repoFilter, repo))
			}

			var activeGoBins map[string]bool
			goOK := false
			if runGo && slices.ContainsFunc(st.Entries, func(r InstallRecord) bool {
				return r.Kind == RecordKindGo && includeRepo(r.Repo)
			}) {
				activeGoBins, goOK = d.resolveActiveGoBins(targets.goActions)
			}

			realReposRoot := ""
			if d.ReposPath != "" {
				realReposRoot = realPath(d.ReposPath)
			}

			for _, entry := range st.Entries {
				if !enabledKinds[entry.Kind] || !includeRepo(entry.Repo) {
					continue
				}

				if targets.isActive(entry, activeGoBins, goOK) {
					continue
				}
				if entry.Kind == RecordKindGo && !goOK {
					continue
				}

				absDst := entry.absDst(d.DstPath)
				if seenDst[absDst] {
					continue
				}

				act, pruneOnly, ok := d.evaluateStaleRecord(entry, absDst, realReposRoot, force)
				if pruneOnly {
					prunedKeys[absDst] = true
					continue
				}
				seenDst[absDst] = true
				if !ok {
					continue
				}

				fmt.Fprintln(d.Stdout, act.String())
				removeCount++
				if apply {
					if err := act.Run(); err != nil {
						d.fail(fmt.Errorf("%s: %w", act.String(), err))
					} else {
						prunedKeys[absDst] = true
					}
				}
			}
		}
	}

	if runDangling {
		for _, act := range d.findDanglingSymlinks(targets.knownDirs, repoFilter, *danglingDepthFlag) {
			absDst := filepath.Clean(act.DstAbsolutePath())
			if seenDst[absDst] {
				continue
			}
			seenDst[absDst] = true
			fmt.Fprintln(d.Stdout, act.String())
			removeCount++
			if apply {
				if err := act.Run(); err != nil {
					d.fail(fmt.Errorf("%s: %w", act.String(), err))
				} else {
					prunedKeys[absDst] = true
				}
			}
		}
	}

	if apply && stateExisted && len(prunedKeys) > 0 {
		if err := pruneInstallState(d.DstPath, st, prunedKeys); err != nil {
			d.fail(fmt.Errorf("write install state: %w", err))
		}
	}

	if !apply && removeCount > 0 {
		fmt.Fprintf(d.Stdout, "Dry run: %d item(s) would be removed. Re-run with -apply to delete.\n", removeCount)
	}

	return nil
}

func pruneInstallState(dstRoot string, st installState, pruned map[string]bool) error {
	st.Entries = slices.DeleteFunc(st.Entries, func(e InstallRecord) bool {
		return pruned[e.absDst(dstRoot)]
	})
	return writeInstallState(dstRoot, st)
}

type forgetPathFilter struct {
	raw        string
	candidates []string
	matched    bool
}

func newForgetPathFilter(dstRoot, arg string) forgetPathFilter {
	pf := forgetPathFilter{raw: arg}
	if filepath.IsAbs(arg) {
		pf.candidates = []string{filepath.Clean(arg)}
		return pf
	}
	if abs, err := filepath.Abs(arg); err == nil {
		pf.candidates = append(pf.candidates, filepath.Clean(abs))
	}
	// Also resolve relative to dstRoot (e.g. ".config/foo" or ".bashrc" as
	// printed by clean), except for explicit cwd-relative paths.
	slash := filepath.ToSlash(arg)
	if slash != "." && slash != ".." && !strings.HasPrefix(slash, "./") && !strings.HasPrefix(slash, "../") {
		dstAbs := filepath.Clean(filepath.Join(dstRoot, filepath.FromSlash(slash)))
		if !slices.Contains(pf.candidates, dstAbs) {
			pf.candidates = append(pf.candidates, dstAbs)
		}
	}
	return pf
}

func (pf *forgetPathFilter) matches(absDst string) bool {
	if slices.ContainsFunc(pf.candidates, func(cand string) bool { return within(absDst, cand) }) {
		pf.matched = true
		return true
	}
	return false
}

func (d *Dotfiles) cleanForget(apply bool, enabledKinds map[RecordKind]bool, posArgs []string) error {
	st, _, err := readInstallState(d.DstPath)
	if err != nil {
		return fmt.Errorf("read install state: %w", err)
	}

	repoFilter, pathFilters := d.splitForgetArgs(st.Entries, posArgs)
	if len(st.Entries) == 0 && len(pathFilters) == 0 {
		return nil
	}

	var loadedRepos map[string]bool
	if d.RepoList != "" {
		loadedRepos = make(map[string]bool, len(d.repos))
		for _, r := range d.repos {
			loadedRepos[filepath.Base(r)] = true
		}
	}
	includeRepo := func(repo string) bool {
		return (loadedRepos == nil || loadedRepos[repo]) &&
			(len(repoFilter) == 0 || slices.Contains(repoFilter, repo))
	}

	needGo := enabledKinds[RecordKindGo] && slices.ContainsFunc(st.Entries, func(r InstallRecord) bool {
		return r.Kind == RecordKindGo && includeRepo(r.Repo)
	})
	targets, activeGoBins, goOK, haveLive := d.loadForgetTargets(len(pathFilters) > 0, needGo)
	if len(pathFilters) == 0 && !haveLive {
		return nil
	}

	type forgetMatch struct {
		entry InstallRecord
		note  string
	}
	var matched []forgetMatch
	prunedKeys := make(map[string]bool)

	for _, entry := range st.Entries {
		if !enabledKinds[entry.Kind] || !includeRepo(entry.Repo) {
			continue
		}
		absDst := entry.absDst(d.DstPath)

		var note string
		if len(pathFilters) > 0 {
			hit := false
			for i := range pathFilters {
				hit = pathFilters[i].matches(absDst) || hit
			}
			if !hit {
				continue
			}
			if haveLive && targets.isActive(entry, activeGoBins, goOK) {
				note = "still active; next install will re-record"
			}
		} else {
			if targets.isActive(entry, activeGoBins, goOK) || (entry.Kind == RecordKindGo && !goOK) {
				continue
			}
		}
		if note == "" && entry.Src != "" {
			note = fmt.Sprintf("from %s", entry.Src)
		}
		matched = append(matched, forgetMatch{entry: entry, note: note})
		prunedKeys[absDst] = true
	}

	var unmatched []string
	for _, pf := range pathFilters {
		if !pf.matched {
			unmatched = append(unmatched, pf.raw)
		}
	}
	if len(unmatched) > 0 {
		return fmt.Errorf("clean -forget: no tracked entries match %s", strings.Join(unmatched, ", "))
	}

	kindLabel := map[RecordKind]string{RecordKindLink: "symlink", RecordKindGo: "go binary"}
	for _, m := range matched {
		kind := kindLabel[m.entry.Kind]
		if kind == "" {
			kind = string(m.entry.Kind)
		}
		if m.note != "" {
			fmt.Fprintf(d.Stdout, "[%s] forget %s: %s (%s)\n", m.entry.Repo, kind, m.entry.Dst, m.note)
		} else {
			fmt.Fprintf(d.Stdout, "[%s] forget %s: %s\n", m.entry.Repo, kind, m.entry.Dst)
		}
	}

	if apply && len(prunedKeys) > 0 {
		if err := pruneInstallState(d.DstPath, st, prunedKeys); err != nil {
			return fmt.Errorf("write install state: %w", err)
		}
	}
	if !apply && len(matched) > 0 {
		fmt.Fprintf(d.Stdout, "Dry run: %d item(s) would be forgotten. Re-run with -apply to update install state.\n", len(matched))
	}
	return nil
}

func (d *Dotfiles) splitForgetArgs(entries []InstallRecord, posArgs []string) ([]string, []forgetPathFilter) {
	knownRepos := make(map[string]bool, len(d.repos)+len(entries))
	for _, r := range d.repos {
		knownRepos[filepath.Base(r)] = true
	}
	knownDsts := make(map[string]bool, len(entries))
	for _, e := range entries {
		knownRepos[e.Repo] = true
		knownDsts[e.Dst] = true
	}

	var repos []string
	var paths []forgetPathFilter
	for _, arg := range posArgs {
		isPath := strings.HasPrefix(arg, ".") || strings.ContainsAny(arg, "/"+string(filepath.Separator)) ||
			(!knownRepos[arg] && knownDsts[arg])
		if isPath {
			paths = append(paths, newForgetPathFilter(d.DstPath, arg))
		} else {
			repos = append(repos, arg)
		}
	}
	return repos, paths
}

// loadForgetTargets loads live repository targets for clean -forget. When quiet
// is true (explicit path arguments), repo load errors are suppressed so broken
// repositories never block forgetting specific paths.
func (d *Dotfiles) loadForgetTargets(quiet, needGo bool) (liveTargets, map[string]bool, bool, bool) {
	loader := d
	if quiet {
		if len(d.repos) == 0 {
			return liveTargets{}, nil, false, false
		}
		loader = &Dotfiles{
			Stdout: io.Discard, Stderr: io.Discard,
			RepoList: d.RepoList, ReposPath: d.ReposPath, DstPath: d.DstPath,
			Force: d.Force, OverwriteSkipped: d.OverwriteSkipped, Copy: d.Copy, Theme: d.Theme,
			repos: d.repos,
		}
	}

	errsBefore := len(loader.runErrors)
	repos := loader.loadRepos(allParts, WithForce(loader.Force), WithOverwriteSkipped(loader.OverwriteSkipped), WithCopy(loader.Copy))
	targets, syncFailed := loader.collectLiveTargets(repos)
	if len(loader.runErrors) > errsBefore || syncFailed {
		if !quiet {
			fmt.Fprintf(d.Stderr, "skipping tracked forget: one or more repositories failed to load\n")
		}
		return liveTargets{}, nil, false, false
	}
	if len(repos) == 0 {
		if !quiet {
			fmt.Fprintf(d.Stderr, "skipping tracked forget: no repositories found\n")
		}
		return liveTargets{}, nil, false, false
	}

	var activeGoBins map[string]bool
	var goOK bool
	if needGo {
		activeGoBins, goOK = loader.resolveActiveGoBins(targets.goActions)
	}
	return targets, activeGoBins, goOK, true
}

// evaluateStaleRecord inspects disk state for a stale InstallRecord and returns
// either a RemoveAction to execute, pruneOnly == true when the artifact is
// already absent from disk, or ok == false when it should be skipped safely.
func (d *Dotfiles) evaluateStaleRecord(entry InstallRecord, absDst, realReposRoot string, force bool) (act *RemoveAction, pruneOnly bool, ok bool) {
	info, err := os.Lstat(absDst)
	if errors.Is(err, fs.ErrNotExist) {
		if d.Verbose {
			fmt.Fprintf(d.Stdout, "[%s] prune missing %s record: %s\n", entry.Repo, entry.Kind, entry.Dst)
		}
		return nil, true, false
	}
	if err != nil {
		d.fail(fmt.Errorf("[%s] %s %s: %w", entry.Repo, entry.Kind, entry.Dst, err))
		return nil, false, false
	}

	// Never follow a symlinked parent directory into -repos when cleaning
	// -dst-rooted entries.
	if entry.Kind != RecordKindGo && realReposRoot != "" && within(realPath(filepath.Dir(absDst)), realReposRoot) {
		if d.Verbose {
			fmt.Fprintf(d.Stdout, "[%s] skip %s: %s (parent resolves inside -repos)\n", entry.Repo, entry.Kind, entry.Dst)
		}
		return nil, false, false
	}

	note := ""
	if entry.Src != "" {
		note = fmt.Sprintf("from %s", entry.Src)
	}

	switch entry.Kind {
	case RecordKindLink:
		if info.Mode()&fs.ModeSymlink == 0 {
			fmt.Fprintf(d.Stdout, "[%s] skip symlink: %s (not a symlink)\n", entry.Repo, entry.Dst)
			return nil, false, false
		}
		target, err := os.Readlink(absDst)
		if err != nil {
			d.fail(fmt.Errorf("[%s] readlink %s: %w", entry.Repo, entry.Dst, err))
			return nil, false, false
		}
		if entry.Target != "" && target != entry.Target && !force {
			fmt.Fprintf(d.Stdout, "[%s] skip symlink: %s (target changed to %s; use -force to remove or -forget to keep)\n", entry.Repo, entry.Dst, target)
			return nil, false, false
		}
		return &RemoveAction{
			Repo:    entry.Repo,
			DstRoot: d.DstPath,
			Dst:     filepath.ToSlash(filepath.Clean(entry.Dst)),
			Kind:    "symlink",
			Note:    note,
		}, false, true

	case RecordKindCopy, RecordKindTemplate, RecordKindGo:
		if !info.Mode().IsRegular() {
			fmt.Fprintf(d.Stdout, "[%s] skip %s: %s (not a regular file)\n", entry.Repo, entry.Kind, entry.Dst)
			return nil, false, false
		}
		if entry.SHA256 != "" {
			sum, err := sha256File(absDst)
			if err != nil {
				d.fail(fmt.Errorf("[%s] %s %s: %w", entry.Repo, entry.Kind, entry.Dst, err))
				return nil, false, false
			}
			if sum != entry.SHA256 && !force {
				fmt.Fprintf(d.Stdout, "[%s] skip %s: %s (modified since install; use -force to remove or -forget to keep)\n", entry.Repo, entry.Kind, entry.Dst)
				return nil, false, false
			}
		}
		if entry.Kind == RecordKindGo {
			return &RemoveAction{
				Repo:    entry.Repo,
				Dst:     filepath.Clean(entry.Dst),
				Kind:    "go binary",
				Note:    note,
				NoPrune: true,
			}, false, true
		}
		return &RemoveAction{
			Repo:    entry.Repo,
			DstRoot: d.DstPath,
			Dst:     filepath.ToSlash(filepath.Clean(entry.Dst)),
			Kind:    string(entry.Kind),
			Note:    note,
		}, false, true

	default:
		if d.Verbose {
			fmt.Fprintf(d.Stdout, "[%s] skip unknown kind %q: %s\n", entry.Repo, entry.Kind, entry.Dst)
		}
		return nil, false, false
	}
}

// resolveActiveGoBins resolves the binary target paths of all active
// GoInstallActions from Go's bin directory and each package's source/go.mod.
// If any active package with Go files fails to resolve, errors are reported
// and ok is false so clean does not delete tracked Go binaries based on an
// incomplete active set.
func (d *Dotfiles) resolveActiveGoBins(actions []*GoInstallAction) (map[string]bool, bool) {
	if len(actions) == 0 {
		return map[string]bool{}, true
	}

	binEnv, err := resolveGoBinEnv()
	if err != nil {
		d.fail(fmt.Errorf("resolve go bin env: %w", err))
		return nil, false
	}

	active := make(map[string]bool, len(actions))
	ok := true
	for _, ga := range actions {
		dirPath := filepath.Join(ga.SrcRoot, ga.Path)
		hasGo, err := hasGoFiles(dirPath)
		if err != nil {
			d.fail(fmt.Errorf("resolve go target %s: %w", ga.String(), err))
			ok = false
			continue
		}
		if !hasGo {
			continue
		}
		target, err := goInstallTarget(dirPath, binEnv)
		if err != nil {
			d.fail(fmt.Errorf("resolve go target %s: %w", ga.String(), err))
			ok = false
			continue
		}
		if target != "" {
			active[filepath.Clean(target)] = true
		}
	}
	if !ok {
		return nil, false
	}
	return active, true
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

// liveTargets holds the active destinations and actions produced by the loaded
// repositories, used by clean to distinguish active artifacts from stale ones
// and to seed dangling-symlink scans.
type liveTargets struct {
	knownDirs     map[string]bool
	directTargets map[string]bool
	dirMappings   []copyDirMapping
	goActions     []*GoInstallAction
}

func (d *Dotfiles) collectLiveTargets(repos []*Repository) (liveTargets, bool) {
	targets := liveTargets{
		knownDirs:     map[string]bool{filepath.Clean(d.DstPath): true},
		directTargets: make(map[string]bool),
	}
	failed := false
	for _, r := range repos {
		actions, err := r.Sync()
		if err != nil {
			failed = true
			d.fail(fmt.Errorf("plan %s: %w", filepath.Base(r.srcRoot), err))
			continue
		}
		for _, a := range actions {
			targets.addSyncAction(d.DstPath, a)
		}
		for _, a := range r.GoInstall() {
			if ga, ok := a.(*GoInstallAction); ok {
				targets.goActions = append(targets.goActions, ga)
			}
		}
	}
	return targets, failed
}

func (t *liveTargets) addSyncAction(dstRoot string, a Action) {
	target, ok := a.(Targeter)
	if !ok {
		return
	}
	dst := target.DstAbsolutePath()
	if dst == "" {
		return
	}
	t.knownDirs[filepath.Dir(dst)] = true

	rel, err := filepath.Rel(dstRoot, dst)
	if err != nil {
		return
	}
	normDst := filepath.ToSlash(filepath.Clean(rel))
	t.directTargets[normDst] = true

	if m, ok := dirCopyMapping(a, normDst); ok {
		t.dirMappings = append(t.dirMappings, m)
	}
}

// isActive reports whether entry is still produced by the current live
// repository configuration.
func (t *liveTargets) isActive(entry InstallRecord, activeGoBins map[string]bool, goOK bool) bool {
	if entry.Kind == RecordKindGo {
		if !goOK {
			return false
		}
		return activeGoBins[filepath.Clean(entry.Dst)]
	}

	normDst := filepath.ToSlash(filepath.Clean(entry.Dst))
	if t.directTargets[normDst] {
		return true
	}

	if entry.Kind == RecordKindCopy {
		for _, m := range t.dirMappings {
			if m.containsSourceFile(normDst) {
				return true
			}
		}
	}

	return false
}

type copyDirMapping struct {
	dstPrefix string // slash-normalized relative to d.DstPath (may be ".")
	srcAbsDir string // absolute path to source directory in a repository
}

// dirCopyMapping returns a source-to-destination directory mapping when a syncs
// a directory. CopyAction records individual files inside copied directories,
// so clean needs these mappings to recognize those files as active, including
// when clean runs without -copy and Sync emits SymlinkAction instead.
func dirCopyMapping(a Action, normDst string) (copyDirMapping, bool) {
	var srcAbs string
	switch act := a.(type) {
	case *CopyAction:
		srcAbs = act.SrcAbsolutePath()
	case *SymlinkAction:
		srcAbs = act.SrcAbsolutePath()
	default:
		return copyDirMapping{}, false
	}

	info, err := os.Stat(srcAbs)
	if err != nil || !info.IsDir() {
		return copyDirMapping{}, false
	}
	return copyDirMapping{
		dstPrefix: normDst,
		srcAbsDir: srcAbs,
	}, true
}

func (m copyDirMapping) containsSourceFile(normDst string) bool {
	var subRel string
	if m.dstPrefix == "." {
		subRel = normDst
	} else if rest, ok := strings.CutPrefix(normDst, m.dstPrefix+"/"); ok {
		subRel = rest
	} else {
		return false
	}
	srcFile := filepath.Join(m.srcAbsDir, filepath.FromSlash(subRel))
	info, err := os.Stat(srcFile)
	return err == nil && !info.IsDir()
}
