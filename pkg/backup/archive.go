package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
)

const partSize = 8 * 1024 * 1024

type partWriter struct {
	stage  string
	buffer []byte
	parts  []Part
}

func (w *partWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		n := min(len(data), partSize-len(w.buffer))
		w.buffer = append(w.buffer, data[:n]...)
		written += n
		data = data[n:]
		if len(w.buffer) == partSize {
			if err := w.flush(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (w *partWriter) flush() error {
	if len(w.buffer) == 0 {
		return nil
	}
	id := digest(w.buffer)
	if err := os.WriteFile(filepath.Join(w.stage, id), w.buffer, 0600); err != nil {
		return err
	}
	w.parts = append(w.parts, Part{id, int64(len(w.buffer))})
	w.buffer = w.buffer[:0]
	return nil
}

func createArchive(ctx context.Context, root *os.Root, entries []Entry, members []string, stage, scope string, progress Reporter) ([]Part, error) {
	lookup := indexEntries(entries)
	parts := &partWriter{stage: stage}
	compressed, err := gzip.NewWriterLevel(parts, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	archive := tar.NewWriter(compressed)
	event := Progress{Phase: "compress", Scope: scope, TotalItems: len(members)}
	for _, name := range members {
		event.TotalBytes += lookup[name].Size
	}
	report(progress, event)
	for _, name := range members {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := lookup[name]
		header := &tar.Header{Name: entry.Path, Size: entry.Size, Mode: int64(entry.Mode), Typeflag: tar.TypeReg, Format: tar.FormatPAX}
		if entry.Directory {
			header.Typeflag = tar.TypeDir
		}
		if err := archive.WriteHeader(header); err != nil {
			return nil, err
		}
		if !entry.Directory {
			hash := sha256.New()
			tracked := progressWriter{target: archive, accepted: func(n int) { event.Bytes += int64(n); report(progress, event) }}
			if err := readSource(ctx, root, entry, io.MultiWriter(tracked, hash)); err != nil {
				return nil, err
			}
			if hex.EncodeToString(hash.Sum(nil)) != entry.SHA256 {
				return nil, fmt.Errorf("source contents changed at %q", name)
			}
		}
		event.Items++
		report(progress, event)
	}
	if err := errors.Join(archive.Close(), compressed.Close()); err != nil {
		return nil, err
	}
	if err := parts.flush(); err != nil {
		return nil, err
	}
	return parts.parts, nil
}

type progressWriter struct {
	target   io.Writer
	accepted func(int)
}

func (w progressWriter) Write(p []byte) (int, error) {
	n, err := w.target.Write(p)
	if n > 0 && w.accepted != nil {
		w.accepted(n)
	}
	return n, err
}

type partReader struct {
	ctx    context.Context
	store  *Store
	parts  []Part
	buffer bytes.Reader
}

func (r *partReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.buffer.Len() == 0 {
		if len(r.parts) == 0 {
			return 0, io.EOF
		}
		part := r.parts[0]
		r.parts = r.parts[1:]
		f, err := os.Open(filepath.Join(r.store.dir, partPath(part)))
		if err != nil {
			return 0, err
		}
		var buffer bytes.Buffer
		err = verifyCopy(r.ctx, f, &buffer, part)
		f.Close()
		if err != nil {
			return 0, err
		}
		r.buffer.Reset(buffer.Bytes())
	}
	return r.buffer.Read(p)
}

func (s *Store) Archive(ctx context.Context, scope, id, destination string, progress Reporter) error {
	rev, err := s.Read(scope, id)
	if err != nil {
		return err
	}
	target, err := s.newOutput(destination)
	if err != nil {
		return err
	}
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	event := Progress{Phase: "assemble", Scope: scope, Revision: id}
	for _, part := range rev.Parts {
		event.TotalBytes += part.Size
	}
	report(progress, event)
	out := progressWriter{output, func(n int) { event.Bytes += int64(n); report(progress, event) }}
	_, err = io.Copy(out, &partReader{ctx: ctx, store: s, parts: rev.Parts})
	if err == nil {
		err = output.Sync()
	}
	err = errors.Join(err, output.Close())
	if err != nil {
		return errors.Join(err, os.Remove(target))
	}
	return nil
}

func (s *Store) newOutput(destination string) (string, error) {
	target, err := resolvedDir(destination)
	if err != nil {
		return "", err
	}
	if overlaps(s.dir, target) {
		return "", fmt.Errorf("output overlaps backup repository")
	}
	return target, nil
}

func (s *Store) chain(scope, id string) ([]Revision, error) {
	var result []Revision
	for id != "" {
		revision, err := s.Read(scope, id)
		if err != nil {
			return nil, err
		}
		result = append(result, revision)
		id = revision.Parent
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("revision is required")
	}
	slices.Reverse(result)
	for i := 1; i < len(result); i++ {
		if err := validateDelta(result[i-1], result[i]); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func validateDelta(previous, current Revision) error {
	changes := diff(previous.Entries, current.Entries)
	members := slices.Concat(changes.Added, changes.Modified)
	slices.Sort(members)
	if previous.Source != current.Source || !slices.Equal(changes.Added, current.Changes.Added) ||
		!slices.Equal(changes.Modified, current.Changes.Modified) || !slices.Equal(changes.Removed, current.Changes.Removed) ||
		!slices.Equal(members, current.Members) {
		return fmt.Errorf("delta %s does not match its parent inventory", current.ID)
	}
	return nil
}

func indexEntries(entries []Entry) map[string]Entry {
	index := make(map[string]Entry, len(entries))
	for _, entry := range entries {
		index[entry.Path] = entry
	}
	return index
}
