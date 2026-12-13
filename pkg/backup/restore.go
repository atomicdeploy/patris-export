package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
)

func (s *Store) Restore(ctx context.Context, scope, id, destination string, progress Reporter) (restoreErr error) {
	chain, err := s.chain(scope, id)
	if err != nil {
		return err
	}
	target, err := s.newOutput(destination)
	if err != nil {
		return err
	}
	if err := os.Mkdir(target, 0700); err != nil {
		return err
	}
	defer func() {
		if restoreErr != nil {
			restoreErr = errors.Join(restoreErr, os.RemoveAll(target))
		}
	}()
	root, err := os.OpenRoot(target)
	if err != nil {
		return err
	}
	defer root.Close()
	var previous []Entry
	for _, revision := range chain {
		if err := applyRemovals(root, previous, revision.Entries); err != nil {
			return err
		}
		if err := s.extract(ctx, revision, root, progress); err != nil {
			return err
		}
		previous = revision.Entries
	}
	// Apply final metadata after all writes, including for directories.
	for _, entry := range slices.Backward(previous) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := root.Chtimes(entry.Path, entry.Modified, entry.Modified); err != nil {
			return err
		}
		if err := root.Chmod(entry.Path, os.FileMode(entry.Mode)); err != nil {
			return err
		}
	}
	report(progress, Progress{Phase: "restored", Scope: scope, Revision: id})
	return nil
}

func applyRemovals(root *os.Root, previous, current []Entry) error {
	index := indexEntries(current)
	// Reverse inventory order removes a directory only after its descendants.
	for _, entry := range slices.Backward(previous) {
		other, ok := index[entry.Path]
		if !ok || other.Directory != entry.Directory {
			if err := root.Remove(entry.Path); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) extract(ctx context.Context, rev Revision, root *os.Root, progress Reporter) error {
	reader, err := gzip.NewReader(&partReader{ctx: ctx, store: s, parts: rev.Parts})
	if err != nil {
		return err
	}
	defer reader.Close()
	archive := tar.NewReader(reader)
	index := indexEntries(rev.Entries)
	event := Progress{Phase: "restore", Scope: rev.Scope, Revision: rev.ID, TotalItems: len(rev.Members)}
	for _, name := range rev.Members {
		event.TotalBytes += index[name].Size
	}
	report(progress, event)
	for _, name := range rev.Members {
		if err := ctx.Err(); err != nil {
			return err
		}
		header, err := archive.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		entry := index[name]
		expectedType := byte(tar.TypeReg)
		if entry.Directory {
			expectedType = tar.TypeDir
		}
		if header.Name != name || header.Typeflag != expectedType || header.Size != entry.Size || header.Mode != int64(entry.Mode) {
			return fmt.Errorf("archive member does not match manifest")
		}
		if entry.Directory {
			if err := root.Mkdir(name, 0700); err != nil && !os.IsExist(err) {
				return err
			}
		} else {
			f, err := root.OpenFile(name, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			out := progressWriter{f, func(n int) { event.Bytes += int64(n); report(progress, event) }}
			if err := errors.Join(verifyCopy(ctx, archive, out, Part{entry.SHA256, entry.Size}), f.Close()); err != nil {
				return err
			}
		}
		event.Items++
		report(progress, event)
	}
	if _, err := archive.Next(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("unexpected extra archive member")
		}
		return err
	}
	if n, err := io.Copy(io.Discard, reader); n != 0 || err != nil {
		return errors.Join(fmt.Errorf("invalid archive trailer"), err)
	}
	return nil
}
