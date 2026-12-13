package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const Project = "project"
const BackupP = "backup_p"

type Selection struct {
	All      bool     `json:"all"`
	Accounts []string `json:"accounts,omitempty"`
}

var accountName = regexp.MustCompile(`^data(n[0-9]*|[0-9]+)$`)

func (s Selection) canonical() (Selection, error) {
	if s.All == (len(s.Accounts) > 0) {
		return Selection{}, fmt.Errorf("select --all-accounts or one or more --account directories")
	}
	result := Selection{All: s.All}
	for _, name := range s.Accounts {
		name = strings.ToLower(strings.TrimSpace(name))
		if !accountName.MatchString(name) {
			return Selection{}, fmt.Errorf("invalid account directory %q", name)
		}
		result.Accounts = append(result.Accounts, name)
	}
	slices.Sort(result.Accounts)
	result.Accounts = slices.Compact(result.Accounts)
	return result, nil
}

type Entry struct {
	Path      string    `json:"path"`
	Directory bool      `json:"directory,omitempty"`
	Mode      uint32    `json:"mode"`
	Modified  time.Time `json:"modified"`
	Size      int64     `json:"size,omitempty"`
	SHA256    string    `json:"sha256,omitempty"`
}

type Progress struct {
	Phase       string `json:"phase"`
	Scope       string `json:"scope,omitempty"`
	Revision    string `json:"revision,omitempty"`
	Items       int    `json:"items,omitempty"`
	TotalItems  int    `json:"total_items,omitempty"`
	Bytes       int64  `json:"bytes,omitempty"`
	TotalBytes  int64  `json:"total_bytes,omitempty"`
	ReusedBytes int64  `json:"reused_bytes,omitempty"`
}

type Reporter func(Progress)

func report(fn Reporter, event Progress) {
	if fn != nil {
		fn(event)
	}
}

type ProcessState string

const (
	Closed  ProcessState = "closed"
	Running ProcessState = "running"
	Unknown ProcessState = "unknown"
)

func scan(ctx context.Context, root *os.Root, scope string, selection Selection, phase string, progress Reporter) ([]Entry, error) {
	var entries []Entry
	found := make(map[string]bool)
	folded := make(map[string]bool)
	var bytes int64
	err := fs.WalkDir(root.FS(), ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || name == "." {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if scope == Project {
			top, _, below := strings.Cut(name, "/")
			top = strings.ToLower(top)
			if top == BackupP || (accountName.MatchString(top) && !selection.All && !slices.Contains(selection.Accounts, top)) {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			if !below && accountName.MatchString(top) {
				if !d.IsDir() {
					return fmt.Errorf("account %q is not an ordinary directory", name)
				}
				found[top] = true
			}
		}
		key := strings.ToLower(name)
		if !safeRelative(name) || folded[key] {
			return fmt.Errorf("unsupported or ambiguous backup path %q", name)
		}
		folded[key] = true
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported source entry %q", name)
		}
		entry := Entry{Path: name, Directory: info.IsDir(), Mode: uint32(info.Mode().Perm()), Modified: info.ModTime().UTC()}
		if !entry.Directory {
			entry.Size = info.Size()
			hash := sha256.New()
			tracked := progressWriter{target: hash, accepted: func(n int) {
				bytes += int64(n)
				report(progress, Progress{Phase: phase, Scope: scope, Items: len(entries), Bytes: bytes})
			}}
			if err := readSource(ctx, root, entry, tracked); err != nil {
				return err
			}
			entry.SHA256 = hex.EncodeToString(hash.Sum(nil))
		}
		entries = append(entries, entry)
		report(progress, Progress{Phase: phase, Scope: scope, Items: len(entries), Bytes: bytes})
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, account := range selection.Accounts {
		if !found[account] {
			return nil, fmt.Errorf("selected account directory %q was not found", account)
		}
	}
	if scope == Project && len(found) == 0 {
		return nil, fmt.Errorf("no Patris account directories found")
	}
	slices.SortFunc(entries, func(a, b Entry) int { return strings.Compare(a.Path, b.Path) })
	return entries, nil
}

func readSource(ctx context.Context, root *os.Root, entry Entry, to io.Writer) error {
	before, err := root.Lstat(entry.Path)
	if err != nil {
		return err
	}
	if !matchesSource(before, entry) {
		return fmt.Errorf("source changed at %q", entry.Path)
	}
	f, err := root.Open(entry.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(before, opened) {
		return fmt.Errorf("source replaced at %q", entry.Path)
	}
	n, err := io.Copy(to, io.LimitReader(contextReader{ctx, f}, entry.Size))
	if err != nil {
		return err
	}
	after, err := root.Lstat(entry.Path)
	if err != nil {
		return err
	}
	if n != entry.Size || !os.SameFile(opened, after) || !matchesSource(after, entry) {
		return fmt.Errorf("source changed while reading %q", entry.Path)
	}
	return nil
}

func matchesSource(info fs.FileInfo, entry Entry) bool {
	return info.Mode().IsRegular() && info.Size() == entry.Size && uint32(info.Mode().Perm()) == entry.Mode && info.ModTime().Equal(entry.Modified)
}

func safeRelative(name string) bool {
	if name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00") || !filepath.IsLocal(filepath.FromSlash(name)) {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.TrimRight(part, ". ") != part {
			return false
		}
		base, _, _ := strings.Cut(strings.ToUpper(part), ".")
		switch base {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
			return false
		}
		if len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '0' && base[3] <= '9' {
			return false
		}
	}
	return path.Clean(name) == name
}

type contextReader struct {
	ctx context.Context
	io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func overlaps(a, b string) bool {
	return containsPath(a, b) || containsPath(b, a)
}

func containsPath(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator))
}

func resolvedDir(name string) (string, error) {
	if name == "" {
		return "", fmt.Errorf("directory path is required")
	}
	absolute, err := filepath.Abs(name)
	if err != nil {
		return "", err
	}
	// Resolve existing ancestors before comparing a future destination with a source.
	resolved, err := filepath.EvalSymlinks(absolute)
	if err == nil {
		return resolved, nil
	}
	if !os.IsNotExist(err) || filepath.Dir(absolute) == absolute {
		return "", err
	}
	if _, statErr := os.Lstat(absolute); !os.IsNotExist(statErr) {
		return "", err
	}
	parent, err := resolvedDir(filepath.Dir(absolute))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(absolute)), nil
}
func describeAccounts(entries []Entry) []Account {
	index := make(map[string]string, len(entries))
	for _, entry := range entries {
		if !entry.Directory {
			index[strings.ToLower(entry.Path)] = entry.Path
		}
	}
	accounts := make([]Account, 0)
	for _, entry := range entries {
		key := strings.ToLower(entry.Path)
		if entry.Directory && accountName.MatchString(key) {
			accounts = append(accounts, Account{entry.Path, index[key+"/company.inf"]})
		}
	}
	return accounts
}
