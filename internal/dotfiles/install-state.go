package dotfiles

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// installStatePath is the file, relative to the destination path, that holds
// the ledger of artifacts installed by dotfiles install.
const installStatePath = ".local/state/dotfiles/installed.toml"

const installStateVersion = 1

// RecordKind identifies the kind of artifact recorded in installed.toml.
type RecordKind string

const (
	RecordKindCopy     RecordKind = "copy"
	RecordKindGo       RecordKind = "go"
	RecordKindTemplate RecordKind = "template"
	RecordKindLink     RecordKind = "link"
)

// installState is the content of the install state file.
type installState struct {
	Version int             `toml:"version"`
	Entries []InstallRecord `toml:"entry,omitempty"`
}

// InstallRecord tracks a single artifact installed by dotfiles.
type InstallRecord struct {
	Kind   RecordKind `toml:"kind"`
	Repo   string     `toml:"repo"`
	Src    string     `toml:"src"`
	Dst    string     `toml:"dst"`              // slash-normalized relative to DstRoot; clean absolute path for kind == "go"
	Target string     `toml:"target,omitempty"` // symlink target path (for kind == "link")
	SHA256 string     `toml:"sha256,omitempty"` // lowercase hex SHA-256 of installed content
}

// absDst returns the absolute path on disk for r relative to dstRoot.
func (r InstallRecord) absDst(dstRoot string) string {
	if r.Kind == RecordKindGo || filepath.IsAbs(r.Dst) {
		return filepath.Clean(r.Dst)
	}
	return filepath.Clean(filepath.Join(dstRoot, filepath.FromSlash(r.Dst)))
}

// readInstallState reads the install ledger in dstRoot. When the file does not
// exist, it returns an empty state with existed == false and err == nil.
func readInstallState(dstRoot string) (installState, bool, error) {
	path := filepath.Join(dstRoot, installStatePath)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return installState{Version: installStateVersion}, false, nil
	}
	if err != nil {
		return installState{}, false, err
	}
	var st installState
	if err := decodeTOML(path, data, &st); err != nil {
		return installState{}, false, err
	}
	if st.Version == 0 {
		st.Version = installStateVersion
	}
	if st.Version != installStateVersion {
		return installState{}, false, fmt.Errorf("%s: unsupported state version %d", path, st.Version)
	}
	return st, true, nil
}

// writeInstallState writes st to the install ledger in dstRoot atomically.
// Entries are sorted deterministically; if the file already has identical
// content, it is not rewritten.
func writeInstallState(dstRoot string, st installState) error {
	st.Version = installStateVersion
	entries := slices.Clone(st.Entries)
	slices.SortFunc(entries, func(a, b InstallRecord) int {
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Dst, b.Dst); c != 0 {
			return c
		}
		return cmp.Compare(a.Repo, b.Repo)
	})
	st.Entries = entries

	data, err := toml.Marshal(st)
	if err != nil {
		return err
	}
	path := filepath.Join(dstRoot, installStatePath)
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".installed-*.toml")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// mergeInstallRecords merges added records into existing, keyed by the
// normalized physical destination path so that changing how a path is managed
// (e.g. copy -> link, link -> copy, or repoA -> repoB) replaces the prior
// record cleanly. When a new link record replaces a directory previously
// populated by copies or templates, prior records strictly inside that
// directory are pruned; conversely, when new records are installed inside a
// path previously recorded as a directory symlink, that ancestor link record
// is pruned.
func mergeInstallRecords(dstRoot string, existing, added []InstallRecord) []InstallRecord {
	byKey := make(map[string]InstallRecord, len(existing)+len(added))
	for _, r := range existing {
		byKey[r.absDst(dstRoot)] = r
	}

	var linkPrefixes []string
	var addedAncestors map[string]bool
	for _, r := range added {
		if r.Kind == RecordKindGo {
			continue
		}
		normDst := filepath.ToSlash(filepath.Clean(r.Dst))
		if r.Kind == RecordKindLink {
			linkPrefixes = append(linkPrefixes, normDst+"/")
		}
		for dir := path.Dir(normDst); dir != "." && dir != "/"; dir = path.Dir(dir) {
			if addedAncestors == nil {
				addedAncestors = make(map[string]bool)
			}
			addedAncestors[dir] = true
		}
	}

	if len(linkPrefixes) > 0 || len(addedAncestors) > 0 {
		for k, r := range byKey {
			if r.Kind == RecordKindGo {
				continue
			}
			normDst := filepath.ToSlash(filepath.Clean(r.Dst))
			if r.Kind == RecordKindLink && addedAncestors[normDst] {
				delete(byKey, k)
				continue
			}
			for _, prefix := range linkPrefixes {
				if strings.HasPrefix(normDst, prefix) {
					delete(byKey, k)
					break
				}
			}
		}
	}

	for _, r := range added {
		byKey[r.absDst(dstRoot)] = r
	}

	out := make([]InstallRecord, 0, len(byKey))
	for _, r := range byKey {
		out = append(out, r)
	}
	return out
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
