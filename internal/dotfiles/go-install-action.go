package dotfiles

import (
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/mod/modfile"
)

// goInstallEnv caches Go's install destination and previously recorded binary
// hashes across GoInstallActions in a single install or clean run.
type goInstallEnv struct {
	binDir         string            // resolved GOBIN or GOPATH/bin
	existingHashes map[string]string // clean abs path -> sha256 from installed.toml
}

type GoInstallAction struct {
	SrcRoot   string
	Path      string
	env       *goInstallEnv
	installed []InstallRecord
}

func (g *GoInstallAction) InstalledRecords() []InstallRecord {
	return g.installed
}

func (g *GoInstallAction) Paths() []string {
	return []string{filepath.Join(g.SrcRoot, g.Path)}
}

func (g *GoInstallAction) SrcAbsolutePath() string {
	return filepath.Join(g.SrcRoot, g.Path)
}

func (g *GoInstallAction) String() string {
	return fmt.Sprintf("[%s] go install %s", filepath.Base(g.SrcRoot), g.Path)
}

func (g *GoInstallAction) Run() error {
	g.installed = nil
	dirPath := filepath.Join(g.SrcRoot, g.Path)
	hasGo, err := hasGoFiles(dirPath)
	if err != nil {
		return err
	}
	if !hasGo {
		return fmt.Errorf("no go files in %s", dirPath)
	}

	env := g.env
	if env == nil {
		env, err = resolveGoBinEnv()
		if err != nil {
			return fmt.Errorf("resolve go env for %s: %w", g.Path, err)
		}
	}

	target, err := goInstallTarget(dirPath, env)
	if err != nil {
		return fmt.Errorf("resolve go install target in %s: %w", g.Path, err)
	}

	var (
		beforeInfo os.FileInfo
		beforeErr  error
	)
	if target != "" {
		beforeInfo, beforeErr = os.Stat(target)
	}

	// Disable VCS stamping so unrelated edits in the enclosing dotfiles
	// repository don't invoke git or invalidate the build cache.
	cmd := exec.Command("go", "install", "-buildvcs=false", ".")
	cmd.Dir = dirPath
	cmd.Env = append(os.Environ(), "GOOS="+runtime.GOOS, "GOARCH="+runtime.GOARCH)
	prefix := fmt.Sprintf("[%s] go install %s: ", filepath.Base(g.SrcRoot), g.Path)
	cmd.Stdout = newPrefixWriter(os.Stdout, prefix)
	cmd.Stderr = newPrefixWriter(os.Stderr, prefix)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go install in %s: %w", g.Path, err)
	}

	if target != "" {
		cleanTarget := filepath.Clean(target)
		var sum string
		reused := false
		if beforeInfo != nil && beforeErr == nil && env.existingHashes != nil {
			if cached := env.existingHashes[cleanTarget]; cached != "" {
				if afterInfo, err := os.Stat(cleanTarget); err == nil &&
					afterInfo.Size() == beforeInfo.Size() &&
					afterInfo.ModTime().Equal(beforeInfo.ModTime()) {
					sum = cached
					reused = true
				}
			}
		}
		if !reused {
			var err error
			sum, err = sha256File(cleanTarget)
			if err != nil {
				return fmt.Errorf("hash go binary %s: %w", cleanTarget, err)
			}
		}
		g.installed = []InstallRecord{{
			Kind:   RecordKindGo,
			Repo:   filepath.Base(g.SrcRoot),
			Src:    filepath.ToSlash(filepath.Clean(g.Path)),
			Dst:    cleanTarget,
			SHA256: sum,
		}}
	}
	return nil
}

// resolveGoBinEnv determines the directory where `go install` places native
// binaries. It avoids spawning `go env` when process env vars (GOBIN, or
// GOPATH when go/env does not configure GOBIN) are sufficient.
func resolveGoBinEnv() (*goInstallEnv, error) {
	if gobin := os.Getenv("GOBIN"); gobin != "" {
		return &goInstallEnv{binDir: filepath.Clean(gobin)}, nil
	}
	if gopath := os.Getenv("GOPATH"); gopath != "" && !goEnvFileSetsGOBIN() {
		if first := firstPathEntry(gopath); first != "" {
			return &goInstallEnv{binDir: filepath.Join(filepath.Clean(first), "bin")}, nil
		}
	}

	out, err := exec.Command("go", "env", "-json", "GOBIN", "GOPATH").Output()
	if err != nil {
		return nil, err
	}
	var env struct {
		GOBIN  string `json:"GOBIN"`
		GOPATH string `json:"GOPATH"`
	}
	if err := json.Unmarshal(out, &env); err != nil {
		return nil, err
	}

	binDir := env.GOBIN
	if binDir == "" {
		first := firstPathEntry(env.GOPATH)
		if first == "" {
			return nil, fmt.Errorf("go env returned empty GOBIN and GOPATH")
		}
		binDir = filepath.Join(first, "bin")
	}
	return &goInstallEnv{binDir: filepath.Clean(binDir)}, nil
}

// goEnvFileSetsGOBIN reports whether Go's persistent env file (GOENV or
// UserConfigDir/go/env) sets a non-empty GOBIN, in which case `go env` takes
// precedence over GOPATH from the process environment.
func goEnvFileSetsGOBIN() bool {
	envPath := os.Getenv("GOENV")
	if envPath == "off" {
		return false
	}
	if envPath == "" {
		cfgDir, err := os.UserConfigDir()
		if err != nil {
			return true // conservative: fall back to `go env`
		}
		envPath = filepath.Join(cfgDir, "go", "env")
	}
	data, err := os.ReadFile(envPath)
	if err != nil {
		return false
	}
	for line := range strings.Lines(string(data)) {
		line = strings.TrimSpace(line)
		if val, ok := strings.CutPrefix(line, "GOBIN="); ok && strings.Trim(val, `"'`) != "" {
			return true
		}
	}
	return false
}

func firstPathEntry(list string) string {
	for _, p := range filepath.SplitList(list) {
		if p != "" {
			return p
		}
	}
	return ""
}

// goInstallTarget computes the installed binary path for dirPath from Go's bin
// directory, the package clause, and any local go.mod. Non-main packages return
// ("", nil).
func goInstallTarget(dirPath string, env *goInstallEnv) (string, error) {
	if env == nil || env.binDir == "" {
		return "", fmt.Errorf("go bin directory not resolved")
	}
	isMain, err := isMainPackage(dirPath)
	if err != nil {
		return "", err
	}
	if !isMain {
		return "", nil
	}

	binName := filepath.Base(filepath.Clean(dirPath))
	if modName, err := localGoModBinaryName(dirPath); err != nil {
		return "", err
	} else if modName != "" {
		binName = modName
	}
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	return filepath.Join(env.binDir, binName), nil
}

// localGoModBinaryName reads dir/go.mod if present and derives the binary name
// that `go install .` produces from its module path. Returns ("", nil) when
// dir/go.mod does not exist.
func localGoModBinaryName(dir string) (string, error) {
	modFile := filepath.Join(dir, "go.mod")
	data, err := os.ReadFile(modFile)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", err
	}
	modPath := strings.TrimSuffix(modfile.ModulePath(data), "/")
	if modPath == "" {
		return "", fmt.Errorf("%s: missing module path", modFile)
	}
	base := path.Base(modPath)
	if base == "" || base == "." || base == "/" {
		return "", fmt.Errorf("%s: invalid module path %q", modFile, modPath)
	}
	return base, nil
}

// isMainPackage reports whether dir contains at least one non-test .go file
// declaring `package main`.
func isMainPackage(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	fset := token.NewFileSet()
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), nil, parser.PackageClauseOnly)
		if err != nil {
			return false, err
		}
		if f.Name != nil && f.Name.Name == "main" {
			return true, nil
		}
	}
	return false, nil
}

func hasGoFiles(dir string) (bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".go") {
			return true, nil
		}
	}
	return false, nil
}
