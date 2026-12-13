package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Endpoint identifies a second filesystem repository or a named rclone remote.
type Endpoint struct {
	Directory string
	Remote    string
	Binary    string
}

type objectEndpoint interface {
	list(context.Context, string) ([]string, error)
	read(context.Context, string, io.Writer) error
	put(context.Context, string, string, Part) error
}

type localEndpoint struct{ *Store }

func (e localEndpoint) list(_ context.Context, scope string) ([]string, error) {
	return e.List(scope)
}

func (e localEndpoint) read(ctx context.Context, rel string, out io.Writer) error {
	file, err := os.Open(filepath.Join(e.dir, rel))
	if err != nil {
		return err
	}
	defer file.Close()
	_, err = io.Copy(out, contextReader{ctx, file})
	return err
}

func (e localEndpoint) put(ctx context.Context, file, rel string, part Part) error {
	return e.publish(ctx, rel, file, part)
}

type rcloneEndpoint struct{ binary, prefix string }

var namedRemote = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_ -]*:[^\\:\x00\r\n]*$`)

func (e rcloneEndpoint) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, e.binary, args...)
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func (e rcloneEndpoint) filename(rel string) string {
	if strings.HasSuffix(e.prefix, ":") {
		return e.prefix + rel
	}
	return strings.TrimRight(e.prefix, "/") + "/" + rel
}

func (e rcloneEndpoint) list(ctx context.Context, scope string) ([]string, error) {
	data, err := e.command(ctx, "lsf", e.filename("revisions/"+scope), "--files-only", "--max-depth", "1").Output()
	if missingRemote(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("rclone list failed: %w", err)
	}
	ids := make([]string, 0)
	for _, name := range strings.Fields(string(data)) {
		if id, ok := strings.CutSuffix(name, ".json"); ok && revisionID.MatchString(id) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

func missingRemote(err error) bool {
	var exit *exec.ExitError
	return errors.As(err, &exit) && (exit.ExitCode() == 3 || exit.ExitCode() == 4)
}

func (e rcloneEndpoint) read(ctx context.Context, rel string, out io.Writer) error {
	cmd := e.command(ctx, "cat", e.filename(rel))
	cmd.Stdout = out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// rclone classifies missing directories and files with exit codes 3 and 4.
		if missingRemote(err) {
			return fs.ErrNotExist
		}
		return fmt.Errorf("rclone read failed for %s: %w", rel, err)
	}
	return nil
}

func (e rcloneEndpoint) put(ctx context.Context, file, rel string, _ Part) error {
	err := e.command(ctx, "copyto", file, e.filename(rel), "--immutable").Run()
	if err != nil {
		return fmt.Errorf("rclone upload failed for %s: %w", rel, err)
	}
	return nil
}

func (s *Store) endpoint(spec Endpoint, writing bool) (objectEndpoint, func(), error) {
	noop := func() {}
	switch {
	case spec.Directory != "" && spec.Remote == "":
		other, err := Open(spec.Directory)
		if err != nil {
			return nil, noop, err
		}
		if overlaps(s.dir, other.dir) {
			return nil, noop, fmt.Errorf("backup repositories overlap")
		}
		if !writing {
			return localEndpoint{other}, noop, nil
		}
		lock, err := other.lock()
		if err != nil {
			return nil, noop, err
		}
		return localEndpoint{other}, func() { lock.Close() }, nil
	case spec.Directory == "" && namedRemote.MatchString(spec.Remote):
		_, folder, _ := strings.Cut(spec.Remote, ":")
		if strings.Trim(folder, "/") == "" || !safeRelative(strings.Trim(folder, "/")) {
			return nil, noop, fmt.Errorf("configure a dedicated rclone remote subdirectory")
		}
		binary := spec.Binary
		if binary == "" {
			binary = "rclone"
		}
		path, err := exec.LookPath(binary)
		if err != nil {
			return nil, noop, fmt.Errorf("rclone executable: %w", err)
		}
		return rcloneEndpoint{path, spec.Remote}, noop, nil
	default:
		return nil, noop, fmt.Errorf("provide one --directory path or a named --remote such as encrypted:patris")
	}
}

type artifact struct {
	rel  string
	part Part
}

func collectParts(chain []Revision) ([]artifact, error) {
	seen := make(map[string]int64)
	var objects []artifact
	for _, rev := range chain {
		for _, part := range rev.Parts {
			if size, ok := seen[part.SHA256]; ok {
				if size != part.Size {
					return nil, fmt.Errorf("conflicting sizes for backup object")
				}
				continue
			}
			seen[part.SHA256] = part.Size
			objects = append(objects, artifact{partPath(part), part})
		}
	}
	return objects, nil
}

// Send uploads the selected revision and all ancestors required to restore it.
// A retry verifies already present data and sends only missing objects.
func (s *Store) Send(ctx context.Context, scope, id string, destination Endpoint, progress Reporter) error {
	chain, err := s.chain(scope, id)
	if err != nil {
		return err
	}
	remote, done, err := s.endpoint(destination, true)
	if err != nil {
		return err
	}
	defer done()
	objects, err := collectParts(chain)
	if err != nil {
		return err
	}
	for _, revision := range chain {
		rel := revisionPath(scope, revision.ID)
		data, err := os.ReadFile(filepath.Join(s.dir, rel))
		if err != nil {
			return err
		}
		objects = append(objects, artifact{rel, checksum(data)})
	}
	event := newTransferProgress("upload", scope, id, objects)
	report(progress, event)
	for _, item := range objects {
		exists, err := checkObject(ctx, remote, item)
		if err != nil {
			return err
		}
		if exists {
			event.ReusedBytes += item.part.Size
		} else {
			file := filepath.Join(s.dir, item.rel)
			if err := verifyFile(ctx, file, item.part); err != nil {
				return err
			}
			if err := remote.put(ctx, file, item.rel, item.part); err != nil {
				return err
			}
			exists, err = checkObject(ctx, remote, item)
			if err != nil {
				return err
			}
			if !exists {
				return fmt.Errorf("uploaded object could not be read back: %s", item.rel)
			}
		}
		event.Items++
		event.Bytes += item.part.Size
		report(progress, event)
	}
	return nil
}

func checksum(data []byte) Part { return Part{digest(data), int64(len(data))} }

func newTransferProgress(phase, scope, id string, objects []artifact) Progress {
	event := Progress{Phase: phase, Scope: scope, Revision: id, TotalItems: len(objects)}
	for _, item := range objects {
		event.TotalBytes += item.part.Size
	}
	return event
}

func checkObject(ctx context.Context, endpoint objectEndpoint, item artifact) (bool, error) {
	// Buffered reads are bounded and ensure that rclone's exit status is known
	// before accepting the bytes. Some backends return an empty cat for no match.
	var data bytes.Buffer
	err := endpoint.read(ctx, item.rel, &boundedWriter{out: &data, left: item.part.Size})
	if errors.Is(err, fs.ErrNotExist) || (err == nil && data.Len() == 0) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if checksum(data.Bytes()) != item.part {
		return false, fmt.Errorf("destination object differs: %s", item.rel)
	}
	return true, nil
}

type boundedWriter struct {
	out  io.Writer
	left int64
}

func (w *boundedWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > w.left {
		return 0, fmt.Errorf("backup object exceeds declared size")
	}
	n, err := w.out.Write(data)
	w.left -= int64(n)
	return n, err
}

// Fetch copies an exact revision and its full ancestry to a local repository.
func (s *Store) Fetch(ctx context.Context, scope, id string, source Endpoint, progress Reporter) error {
	if !scopeOK(scope) || !revisionID.MatchString(id) {
		return fmt.Errorf("invalid scope or revision ID")
	}
	remote, done, err := s.endpoint(source, false)
	if err != nil {
		return err
	}
	defer done()
	var chain []Revision
	manifests := make(map[string][]byte)
	for next := id; next != ""; {
		var data bytes.Buffer
		if err := remote.read(ctx, revisionPath(scope, next), &boundedWriter{out: &data, left: 64 << 20}); err != nil {
			return err
		}
		revision, err := decodeRevision(data.Bytes(), scope, next)
		if err != nil {
			return err
		}
		manifests[revision.ID] = data.Bytes()
		chain = append(chain, revision)
		next = revision.Parent
	}
	slices.Reverse(chain)
	for i := 1; i < len(chain); i++ {
		if err := validateDelta(chain[i-1], chain[i]); err != nil {
			return err
		}
	}
	objects, err := collectParts(chain)
	if err != nil {
		return err
	}
	for _, revision := range chain {
		objects = append(objects, artifact{revisionPath(scope, revision.ID), checksum(manifests[revision.ID])})
	}
	lock, err := s.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	event := newTransferProgress("download", scope, id, objects)
	report(progress, event)
	for _, item := range objects {
		file := filepath.Join(s.dir, item.rel)
		switch err := verifyFile(ctx, file, item.part); {
		case err == nil:
			event.ReusedBytes += item.part.Size
		case !os.IsNotExist(err):
			return err
		default:
			err := writeFile(file, func(out io.Writer) error {
				if data, ok := manifestBytes(item.rel, manifests); ok {
					_, err := out.Write(data)
					return err
				}
				var data bytes.Buffer
				if err := remote.read(ctx, item.rel, &boundedWriter{out: &data, left: item.part.Size}); err != nil {
					return err
				}
				return verifyCopy(ctx, &data, out, item.part)
			})
			if err != nil {
				return err
			}
		}
		event.Items++
		event.Bytes += item.part.Size
		report(progress, event)
	}
	return nil
}

func manifestBytes(rel string, manifests map[string][]byte) ([]byte, bool) {
	id := strings.TrimSuffix(filepath.Base(rel), ".json")
	b, ok := manifests[id]
	return b, ok
}

// ValidateDestination rejects a mounted repository that aliases any live source.
func ValidateDestination(destination Endpoint, sources ...string) error {
	if destination.Directory == "" {
		return nil
	}
	other, err := resolvedDir(destination.Directory)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if source == "" {
			continue
		}
		directory, err := resolvedDir(source)
		if err != nil {
			return err
		}
		if overlaps(other, directory) {
			return fmt.Errorf("delivery directory overlaps a backup source")
		}
	}
	return nil
}

func (s *Store) RemoteList(ctx context.Context, scope string, source Endpoint) ([]string, error) {
	if !scopeOK(scope) {
		return nil, fmt.Errorf("unknown backup scope %q", scope)
	}
	remote, done, err := s.endpoint(source, false)
	if err != nil {
		return nil, err
	}
	defer done()
	return remote.list(ctx, scope)
}

// SendOnce records successful configured deliveries and retries previously
// queued revisions before the current one. Explicit Send always reads back.
func (s *Store) SendOnce(ctx context.Context, scope, id string, destination Endpoint, progress Reporter) error {
	if !scopeOK(scope) || !revisionID.MatchString(id) {
		return fmt.Errorf("invalid scope or revision ID")
	}
	identity := destination.Remote
	if destination.Directory != "" {
		directory, err := resolvedDir(destination.Directory)
		if err != nil {
			return err
		}
		identity = directory
	}
	lock, err := s.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	queue := filepath.Join("delivery", digest([]byte(identity)), scope)
	pending := filepath.Join(queue, id+".pending")
	complete := filepath.Join(queue, id+".json")
	if _, err := os.Stat(filepath.Join(s.dir, complete)); os.IsNotExist(err) {
		if err := s.writeMetadata(pending, []byte(id)); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	files, err := os.ReadDir(filepath.Join(s.dir, queue))
	if err != nil {
		return err
	}
	for _, file := range files {
		rev, ok := strings.CutSuffix(file.Name(), ".pending")
		if !ok || !revisionID.MatchString(rev) {
			continue
		}
		completed := filepath.Join(queue, rev+".json")
		if _, err := os.Stat(filepath.Join(s.dir, completed)); os.IsNotExist(err) {
			if err := s.Send(ctx, scope, rev, destination, progress); err != nil {
				return err
			}
			receipt, err := json.Marshal(struct {
				Revision string    `json:"revision"`
				Verified time.Time `json:"verified"`
			}{rev, time.Now().UTC()})
			if err != nil {
				return err
			}
			if err := s.writeMetadata(completed, receipt); err != nil {
				return err
			}
		} else if err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(s.dir, queue, file.Name())); err != nil {
			return err
		}
	}
	return nil
}
