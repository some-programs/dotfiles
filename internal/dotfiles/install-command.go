package dotfiles

import (
	"flag"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

const maxGoInstallWorkers = 6

// InstallCommand runs dotfiles install: it runs the actions of every
// repository, or only those that its arguments select.
func (d *Dotfiles) InstallCommand(args []string) error {
	sel, err := d.parseSyncArgs("install", "Synchronize the dotfiles: run the actions of every repository", args)
	if err != nil {
		return err
	}
	d.sync(false, false, sel, eventInstall)
	return nil
}

// parseSyncArgs parses the arguments of install and plan, whose usage line
// starts with the description desc.
func (d *Dotfiles) parseSyncArgs(name, desc string, args []string) (selection, error) {
	fs := flag.NewFlagSet("dotfiles "+name, flag.ContinueOnError)
	fs.SetOutput(d.Stderr)
	fs.Usage = func() {
		fmt.Fprintf(d.Stderr, "Usage: dotfiles %s [repo|path...]\n\n", name)
		fmt.Fprintf(d.Stderr, "%s,\n", desc)
		fmt.Fprintf(d.Stderr, "or only the actions that the arguments select: all actions of a named\n")
		fmt.Fprintf(d.Stderr, "repository, and the actions that read or write a path or something inside\n")
		fmt.Fprintf(d.Stderr, "it. An argument that is . or .. or contains a / is a path.\n")
		fmt.Fprintf(d.Stderr, "See dotfiles doc installing part.\n")
	}
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	sel, err := d.parseSelection(fs.Args())
	if err != nil {
		fmt.Fprintf(d.Stderr, "%s: %v\n\n", name, err)
		fs.Usage()
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return sel, nil
}

// sync runs the actions of every repository that sel selects, or prints
// them if isPlan. On eventTheme, [[go]] packages are not installed and the
// [[script]] entries of eventTheme run instead of those of eventInstall.
// If isPlan and showDiff are true, actions that implement Differ also print
// the unified diff of their changes.
func (d *Dotfiles) sync(isPlan bool, showDiff bool, sel selection, event string) {
	var (
		allActions     []Action
		allGoInstall   []Action
		allPreScripts  []Action
		allPostScripts []Action
	)

	for _, r := range d.loadRepos(allParts, WithForce(d.Force), WithOverwriteSkipped(d.OverwriteSkipped), WithCopy(d.Copy), WithEvent(event)) {
		name := filepath.Base(r.srcRoot)
		actions, err := r.Sync()
		if err != nil {
			fmt.Fprintf(d.Stderr, "error planning %s: %v\n", r.srcRoot, err)
			d.collectErr(fmt.Errorf("plan %s: %w", name, err))
			continue
		}
		allActions = append(allActions, sel.filter(r, actions)...)

		allPreScripts = append(allPreScripts, sel.filter(r, r.PreScript())...)
		allPostScripts = append(allPostScripts, sel.filter(r, r.PostScript())...)
		if event != eventTheme {
			allGoInstall = append(allGoInstall, sel.filter(r, r.GoInstall())...)
		}
	}
	if args := sel.unmatched(); len(args) > 0 {
		d.fail(fmt.Errorf("nothing selected by %s", strings.Join(args, ", ")))
	}

	all := slices.Concat(allGoInstall, allPreScripts, allActions, allPostScripts)

	// Check for multiple actions targeting the same destination path
	destMap := make(map[string][]Action)
	for _, action := range all {
		if t, ok := action.(Targeter); ok {
			dst := t.DstAbsolutePath()
			if dst != "" {
				destMap[dst] = append(destMap[dst], action)
			}
		}
	}

	for dst, actions := range destMap {
		if hasCollision(actions) {
			fmt.Fprintf(d.Stderr, "Warning: multiple actions target the same destination: %s\n", dst)
			for _, action := range actions {
				fmt.Fprintf(d.Stderr, "  - %s\n", action.String())
			}
		}
	}

	if isPlan {
		for _, action := range all {
			fmt.Fprintf(d.Stdout, "plan: %s\n", action.String())
			if showDiff {
				if differ, ok := action.(Differ); ok {
					diff, err := differ.Diff()
					if err != nil {
						fmt.Fprintf(d.Stderr, "diff error: %v\n", err)
					} else if diff != "" {
						fmt.Fprint(d.Stdout, diff)
					}
				}
			}
		}
		return
	}

	if len(allGoInstall) > 0 {
		if env, err := resolveGoBinEnv(); err == nil {
			if d.DstPath != "" {
				if st, existed, err := readInstallState(d.DstPath); err == nil && existed {
					env.existingHashes = make(map[string]string)
					for _, e := range st.Entries {
						if e.Kind == RecordKindGo && e.SHA256 != "" {
							env.existingHashes[filepath.Clean(e.Dst)] = e.SHA256
						}
					}
				}
			}
			for _, a := range allGoInstall {
				if ga, ok := a.(*GoInstallAction); ok {
					ga.env = env
				}
			}
		}
	}

	d.runActionsParallel(allGoInstall, maxGoInstallWorkers)
	for _, action := range slices.Concat(allPreScripts, allActions, allPostScripts) {
		d.runAction(action)
	}

	if d.DstPath != "" {
		var records []InstallRecord
		for _, action := range slices.Concat(allGoInstall, allActions) {
			if rec, ok := action.(Recorder); ok {
				records = append(records, rec.InstalledRecords()...)
			}
		}
		if len(records) > 0 {
			d.recordInstalled(records)
		}
	}
}

func (d *Dotfiles) recordInstalled(records []InstallRecord) {
	st, _, err := readInstallState(d.DstPath)
	if err != nil {
		d.fail(fmt.Errorf("read install state: %w", err))
		return
	}
	st.Entries = mergeInstallRecords(d.DstPath, st.Entries, records)
	if err := writeInstallState(d.DstPath, st); err != nil {
		d.fail(fmt.Errorf("write install state: %w", err))
	}
}

func (d *Dotfiles) runAction(action Action) {
	if d.Verbose {
		fmt.Fprintf(d.Stdout, "%s\n", action.String())
	}
	if err := action.Run(); err != nil {
		if d.Verbose {
			fmt.Fprintf(d.Stderr, "error: %v\n", err)
		}
		d.collectErr(fmt.Errorf("%s: %w", action.String(), err))
	}
}

// runActionsParallel runs actions concurrently using a bounded worker pool
// capped at maxWorkers (and GOMAXPROCS). Errors are collected in the original
// action order.
func (d *Dotfiles) runActionsParallel(actions []Action, maxWorkers int) {
	if len(actions) == 0 {
		return
	}
	workers := min(len(actions), max(1, maxWorkers), max(1, runtime.GOMAXPROCS(0)))
	if workers <= 1 {
		for _, a := range actions {
			d.runAction(a)
		}
		return
	}

	errs := make([]error, len(actions))
	jobs := make(chan int, len(actions))
	for i := range actions {
		jobs <- i
	}
	close(jobs)

	var outMu sync.Mutex
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range jobs {
				a := actions[i]
				if d.Verbose {
					outMu.Lock()
					fmt.Fprintf(d.Stdout, "%s\n", a.String())
					outMu.Unlock()
				}
				if err := a.Run(); err != nil {
					if d.Verbose {
						outMu.Lock()
						fmt.Fprintf(d.Stderr, "error: %s: %v\n", a.String(), err)
						outMu.Unlock()
					}
					errs[i] = fmt.Errorf("%s: %w", a.String(), err)
				}
			}
		})
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			d.collectErr(err)
		}
	}
}
