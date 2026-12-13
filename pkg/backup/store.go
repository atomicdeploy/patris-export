package backup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

const format = 1

var objectID = regexp.MustCompile(`^[a-f0-9]{64}$`)
var revisionID = regexp.MustCompile(`^[0-9]{8}T[0-9]{15}Z-[a-f0-9]{64}$`)

const idTime = "20060102T150405.000000000Z"

type Store struct{ dir string }

type Part struct {
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

type Changes struct {
	Added    []string `json:"added,omitempty"`
	Modified []string `json:"modified,omitempty"`
	Removed  []string `json:"removed,omitempty"`
}

type Account struct {
	Name        string `json:"name"`
	CompanyInfo string `json:"company_inf,omitempty"`
}

type Revision struct {
	ID          string       `json:"-"`
	Format      int          `json:"format"`
	Scope       string       `json:"scope"`
	Created     time.Time    `json:"created"`
	Kind        string       `json:"kind"`
	Parent      string       `json:"parent,omitempty"`
	Source      string       `json:"source_identity"`
	Selection   Selection    `json:"selection"`
	Trigger     string       `json:"trigger"`
	PatrisStart ProcessState `json:"patris_start"`
	PatrisEnd   ProcessState `json:"patris_end"`
	Accounts    []Account    `json:"accounts,omitempty"`
	Entries     []Entry      `json:"entries"`
	Changes     Changes      `json:"changes"`
	Members     []string     `json:"archive_members"`
	Parts       []Part       `json:"archive_parts"`
}

type CaptureOptions struct {
	ProjectRoot      string
	BackupPRoot      string
	Selection        Selection
	Full             bool
	AllowUnconfirmed bool
	Trigger          string
	Schedule         *ScheduleSlot
	Progress         Reporter
}

type Result struct {
	Scope    string        `json:"scope"`
	Revision string        `json:"revision"`
	Kind     string        `json:"kind"`
	Reused   bool          `json:"reused"`
	Schedule *ScheduleSlot `json:"schedule,omitempty"`
}

func Open(directory string) (*Store, error) {
	dir, err := resolvedDir(directory)
	if err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

func (s *Store) lock() (*os.File, error) {
	if err := os.MkdirAll(s.dir, 0700); err != nil {
		return nil, err
	}
	lock, err := os.OpenFile(filepath.Join(s.dir, ".backup.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := tryLock(lock); err != nil {
		lock.Close()
		return nil, fmt.Errorf("cannot acquire backup repository lock: %w", err)
	}
	return lock, nil
}

func (s *Store) Capture(ctx context.Context, opts CaptureOptions) ([]Result, error) {
	return s.capture(ctx, opts, PatrisState, time.Now)
}

func (s *Store) capture(ctx context.Context, opts CaptureOptions, probe func(context.Context) ProcessState, clock func() time.Time) ([]Result, error) {
	type source struct {
		scope, directory string
		selection        Selection
	}
	var sources []source
	switch opts.Trigger {
	case "", "manual":
		opts.Trigger = "manual"
	case "external", "scheduled", "patris_closed", "shutdown":
	default:
		return nil, fmt.Errorf("unsupported backup trigger %q", opts.Trigger)
	}
	if opts.Schedule != nil && !opts.Schedule.valid() {
		return nil, fmt.Errorf("invalid schedule slot")
	}
	if opts.ProjectRoot != "" {
		selection, err := opts.Selection.canonical()
		if err != nil {
			return nil, err
		}
		directory, err := resolvedDir(opts.ProjectRoot)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source{Project, directory, selection})
	} else if opts.Selection.All || len(opts.Selection.Accounts) != 0 {
		return nil, fmt.Errorf("account selection applies to --project only")
	}
	if opts.BackupPRoot != "" {
		directory, err := resolvedDir(opts.BackupPRoot)
		if err != nil {
			return nil, err
		}
		sources = append(sources, source{BackupP, directory, Selection{}})
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("configure --project, --backup-p, or both")
	}
	for _, current := range sources {
		if overlaps(s.dir, current.directory) {
			return nil, fmt.Errorf("repository overlaps the %s source", current.scope)
		}
	}
	if len(sources) == 2 && overlaps(sources[0].directory, sources[1].directory) &&
		!strings.EqualFold(filepath.Join(sources[0].directory, BackupP), sources[1].directory) {
		return nil, fmt.Errorf("overlapping sources require backup_p to be the direct project child")
	}
	lock, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer lock.Close()
	var results []Result
	var errs []error
	for _, current := range sources {
		result, err := s.captureScope(ctx, opts, current.scope, current.directory, current.selection, probe, clock)
		if result.Revision != "" {
			results = append(results, result)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", current.scope, err))
		}
		if ctx.Err() != nil {
			break
		}
	}
	return results, errors.Join(errs...)
}

func (s *Store) captureScope(ctx context.Context, opts CaptureOptions, scope, directory string, selection Selection, probe func(context.Context) ProcessState, clock func() time.Time) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	selectionJSON, _ := json.Marshal(selection)
	identity := digest(append(append([]byte(directory), 0), selectionJSON...))
	plan, err := s.plan(scope, identity, opts.Schedule)
	if err != nil {
		return Result{}, err
	}
	if plan != nil && plan.Revision != "" {
		revision, err := s.Read(scope, plan.Revision)
		return Result{scope, plan.Revision, revision.Kind, true, opts.Schedule}, err
	}
	ids, err := s.List(scope)
	if err != nil {
		return Result{}, err
	}
	var previous Revision
	if len(ids) != 0 {
		previous, err = s.Read(scope, ids[len(ids)-1])
		if err != nil {
			return Result{}, err
		}
	}
	started := probe(ctx)
	if !opts.AllowUnconfirmed && started != Closed {
		return Result{}, fmt.Errorf("Patris must be closed; current state is %s", started)
	}
	root, err := os.OpenRoot(directory)
	if err != nil {
		return Result{}, err
	}
	defer root.Close()
	rootInfo, err := root.Stat(".")
	if err != nil {
		return Result{}, err
	}
	entries, err := scan(ctx, root, scope, selection, "scan", opts.Progress)
	if err != nil {
		return Result{}, err
	}
	startingChain := previous.ID == "" || previous.Source != identity
	full := opts.Full || startingChain || (plan != nil && plan.Full)
	priorEntries := previous.Entries
	if startingChain {
		priorEntries = nil
	}
	changes := diff(priorEntries, entries)
	unchanged := !startingChain && len(changes.Added)+len(changes.Modified)+len(changes.Removed) == 0
	reusing := unchanged && (!full || previous.Kind == "full")
	members := slices.Concat(changes.Added, changes.Modified)
	if full {
		members = make([]string, 0, len(entries))
		for _, entry := range entries {
			members = append(members, entry.Path)
		}
	}
	slices.Sort(members)

	var stage string
	var parts []Part
	if !reusing {
		stage, err = os.MkdirTemp(s.dir, ".capture-")
		if err != nil {
			return Result{}, err
		}
		defer os.RemoveAll(stage)
		parts, err = createArchive(ctx, root, entries, members, stage, scope, opts.Progress)
		if err != nil {
			return Result{}, err
		}
	}
	verified, err := scan(ctx, root, scope, selection, "verify_source", opts.Progress)
	if err != nil {
		return Result{}, err
	}
	if !slices.EqualFunc(entries, verified, sameCaptureEntry) {
		return Result{}, fmt.Errorf("source changed during capture")
	}
	currentRoot, err := os.Lstat(directory)
	if err != nil {
		return Result{}, err
	}
	if !os.SameFile(rootInfo, currentRoot) {
		return Result{}, fmt.Errorf("source directory was replaced during capture")
	}
	ended := probe(ctx)
	if !opts.AllowUnconfirmed && ended != Closed {
		return Result{}, fmt.Errorf("Patris state at verification was %s", ended)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if reusing {
		chain, err := s.chain(scope, previous.ID)
		if err != nil {
			return Result{}, err
		}
		parts, err := collectParts(chain)
		if err != nil {
			return Result{}, err
		}
		for _, part := range parts {
			info, err := os.Stat(filepath.Join(s.dir, part.rel))
			if err != nil {
				return Result{}, err
			}
			if !info.Mode().IsRegular() || info.Size() != part.part.Size {
				return Result{}, fmt.Errorf("stored backup part has unexpected size or type")
			}
		}
		return s.finishCapture(previous, true, opts, plan)
	}
	now := clock().UTC()
	if !now.After(previous.Created) {
		now = previous.Created.Add(time.Nanosecond)
	}
	revision := Revision{Format: format, Scope: scope, Created: now, Kind: "delta", Parent: previous.ID,
		Source: identity, Selection: selection, Trigger: opts.Trigger, PatrisStart: started, PatrisEnd: ended,
		Entries: entries, Changes: changes, Members: members, Parts: parts}
	if scope == Project {
		revision.Accounts = describeAccounts(entries)
	}
	if full {
		revision.Kind, revision.Parent = "full", ""
	}
	data, err := json.MarshalIndent(revision, "", "  ")
	if err != nil {
		return Result{}, err
	}
	revision.ID = strings.ReplaceAll(now.Format(idTime), ".", "") + "-" + digest(data)
	// Write archive parts first so a published manifest always has its payload.
	for _, part := range parts {
		rel := partPath(part)
		if err := s.publish(ctx, rel, filepath.Join(stage, part.SHA256), part); err != nil {
			return Result{}, err
		}
	}
	if err := s.writeMetadata(revisionPath(scope, revision.ID), data); err != nil {
		return Result{}, err
	}
	return s.finishCapture(revision, false, opts, plan)
}

func (s *Store) finishCapture(revision Revision, reused bool, opts CaptureOptions, plan *scheduleReceipt) (Result, error) {
	result := Result{revision.Scope, revision.ID, revision.Kind, reused, opts.Schedule}
	if plan != nil {
		plan.Revision = revision.ID
		data, err := json.Marshal(plan)
		if err != nil {
			return result, err
		}
		if err = s.writeMetadata(schedulePath(revision.Scope, plan), data); err != nil {
			return result, err
		}
	}
	phase := "captured"
	if reused {
		phase = "unchanged"
	}
	report(opts.Progress, Progress{Phase: phase, Scope: revision.Scope, Revision: revision.ID})
	return result, nil
}

func diff(old, current []Entry) Changes {
	previous := make(map[string]Entry, len(old))
	for _, entry := range old {
		previous[entry.Path] = entry
	}
	var changes Changes
	for _, entry := range current {
		prior, ok := previous[entry.Path]
		switch {
		case !ok:
			changes.Added = append(changes.Added, entry.Path)
		case prior.SHA256 != entry.SHA256 || prior.Directory != entry.Directory || prior.Mode != entry.Mode:
			changes.Modified = append(changes.Modified, entry.Path)
		}
		delete(previous, entry.Path)
	}
	for name := range previous {
		changes.Removed = append(changes.Removed, name)
	}
	slices.Sort(changes.Removed)
	return changes
}

func scopeOK(scope string) bool            { return scope == Project || scope == BackupP }
func partPath(part Part) string            { return "objects/" + part.SHA256[:2] + "/" + part.SHA256 + ".part" }
func revisionPath(scope, id string) string { return "revisions/" + scope + "/" + id + ".json" }

func (s *Store) List(scope string) ([]string, error) {
	if !scopeOK(scope) {
		return nil, fmt.Errorf("unknown backup scope %q", scope)
	}
	files, err := os.ReadDir(filepath.Join(s.dir, "revisions", scope))
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(files))
	for _, file := range files {
		id, ok := strings.CutSuffix(file.Name(), ".json")
		if ok && revisionID.MatchString(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (s *Store) Read(scope, id string) (Revision, error) {
	if !scopeOK(scope) || !revisionID.MatchString(id) {
		return Revision{}, fmt.Errorf("invalid scope or revision ID")
	}
	data, err := os.ReadFile(filepath.Join(s.dir, revisionPath(scope, id)))
	if err != nil {
		return Revision{}, err
	}
	return decodeRevision(data, scope, id)
}

func decodeRevision(data []byte, scope, id string) (Revision, error) {
	var r Revision
	if !scopeOK(scope) || !revisionID.MatchString(id) || !strings.HasSuffix(id, "-"+digest(data)) {
		return r, fmt.Errorf("revision manifest checksum or identity mismatch")
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, err
	}
	if r.Format != format || r.Scope != scope || !strings.HasPrefix(id, strings.ReplaceAll(r.Created.UTC().Format(idTime), ".", "")+"-") {
		return r, fmt.Errorf("incompatible revision manifest")
	}
	if (r.Kind != "full" || r.Parent != "") && (r.Kind != "delta" || !revisionID.MatchString(r.Parent) || r.Parent >= id) {
		return r, fmt.Errorf("invalid revision ancestry")
	}
	if len(r.Parts) == 0 {
		return r, fmt.Errorf("archive has no parts")
	}
	for _, part := range r.Parts {
		if !objectID.MatchString(part.SHA256) || part.Size < 1 || part.Size > partSize {
			return r, fmt.Errorf("invalid archive part")
		}
	}
	seen := make(map[string]Entry, len(r.Entries))
	folded := make(map[string]bool, len(r.Entries))
	for i, e := range r.Entries {
		if i > 0 && r.Entries[i-1].Path >= e.Path {
			return r, fmt.Errorf("unsorted inventory")
		}
		fold := strings.ToLower(e.Path)
		if !safeRelative(e.Path) || folded[fold] || e.Mode > 0777 ||
			(e.Directory && (e.Size != 0 || e.SHA256 != "")) ||
			(!e.Directory && (e.Size < 0 || !objectID.MatchString(e.SHA256))) {
			return r, fmt.Errorf("invalid inventory entry")
		}
		seen[e.Path], folded[fold] = e, true
	}
	for _, e := range r.Entries {
		if parent, _, ok := cutParent(e.Path); ok && !seen[parent].Directory {
			return r, fmt.Errorf("invalid inventory hierarchy")
		}
	}
	if r.Kind == "full" && len(r.Members) != len(r.Entries) {
		return r, fmt.Errorf("incomplete full archive manifest")
	}
	if !slices.IsSorted(r.Members) {
		return r, fmt.Errorf("unsorted archive members")
	}
	for i, member := range r.Members {
		if _, ok := seen[member]; !ok || (i > 0 && member == r.Members[i-1]) {
			return r, fmt.Errorf("invalid archive member")
		}
	}
	r.ID = id
	return r, nil
}

func cutParent(name string) (string, string, bool) {
	i := strings.LastIndexByte(name, '/')
	if i < 0 {
		return "", name, false
	}
	return name[:i], name[i+1:], true
}

func digest(b []byte) string { sum := sha256.Sum256(b); return hex.EncodeToString(sum[:]) }

func (s *Store) writeMetadata(rel string, data []byte) error {
	return writeFile(filepath.Join(s.dir, rel), func(out io.Writer) error { _, err := out.Write(data); return err })
}

func writeFile(destination string, write func(io.Writer) error) error {
	dir := filepath.Dir(destination)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".pending-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = write(f)
	if err == nil {
		err = f.Sync()
	}
	err = errors.Join(err, f.Close())
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), destination)
}

func (s *Store) publish(ctx context.Context, rel, source string, expected Part) error {
	destination := filepath.Join(s.dir, rel)
	err := verifyFile(ctx, destination, expected)
	if err == nil {
		return nil
	}
	if !os.IsNotExist(err) {
		return err
	}
	f, err := os.Open(source)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeFile(destination, func(out io.Writer) error { return verifyCopy(ctx, f, out, expected) })
}

func verifyFile(ctx context.Context, name string, expected Part) error {
	f, err := os.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return verifyCopy(ctx, f, io.Discard, expected)
}

func verifyCopy(ctx context.Context, from io.Reader, to io.Writer, expected Part) error {
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(to, hash), io.LimitReader(contextReader{ctx, from}, expected.Size+1))
	if err != nil {
		return err
	}
	if n != expected.Size || hex.EncodeToString(hash.Sum(nil)) != expected.SHA256 {
		return fmt.Errorf("backup object size or SHA-256 mismatch")
	}
	return nil
}

// Windows may expose a pending directory timestamp update on first enumeration.
// Membership and file contents establish stability, while file mtimes must agree.
func sameCaptureEntry(a, b Entry) bool {
	if a.Directory && b.Directory {
		return a.Path == b.Path && a.Mode == b.Mode
	}
	return a == b
}
