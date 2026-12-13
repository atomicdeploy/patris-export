package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/updateout"
	"github.com/atomicdeploy/patris-export/pkg/watcher"
)

const nativeInvoicePDFKind = "patris.invoice.pdf.ready"
const nativeInvoicePDFLimit = 16 << 20
const nativeInvoicePDFEntries = 4096
const nativeInvoicePDFScanBytes = 256 << 20
const nativeInvoicePDFQuiet = 450 * time.Millisecond

var errNativeInvoicePDF = errors.New("native_invoice_pdf_custody_unavailable")
var errNativeInvoicePDFLinked = errors.New("native_invoice_pdf_linked_entry")

// No filename, local path, document ID, customer detail or attachment grant
// is serialized in the ready event. Association is an independent proof.
type nativeInvoicePDFEvent struct {
	Kind       string    `json:"kind"`
	EventID    string    `json:"event_id"`
	SourceID   string    `json:"source_id"`
	ScopeSHA   string    `json:"folder_scope_sha256"`
	FileSHA    string    `json:"file_sha256"`
	ByteLength int64     `json:"byte_length"`
	ObservedAt time.Time `json:"observed_at"`
}

type nativeInvoicePDFFile struct {
	Length   int64     `json:"length"`
	Modified time.Time `json:"modified_at"`
}

type nativeInvoicePDFState struct {
	ScopeSHA string                          `json:"folder_scope_sha256"`
	FloorAt  time.Time                       `json:"floor_at"`
	Files    map[string]nativeInvoicePDFFile `json:"files"`
	// Empty value denotes a silent baseline hash. Nonempty values hold
	// exact opaque events keyed by SHA256 of the original PDF bytes.
	Digests map[string]string `json:"digests"`
}

func nativePDFID(source, folder, artifact string) string {
	raw, _ := json.Marshal([3]string{source, folder, artifact})
	return lifecycleHash(append([]byte(nativeInvoicePDFKind+"\x00"), raw...))
}

func (state *nativeInvoicePDFState) valid(source string) bool {
	if state == nil || !validDiscoveryDigest(state.ScopeSHA) || state.FloorAt.IsZero() ||
		state.Files == nil || state.Digests == nil || len(state.Files) > nativeInvoicePDFEntries || len(state.Digests) > nativeInvoicePDFEntries {
		return false
	}
	for id, file := range state.Files {
		if !validDiscoveryDigest("sha256:"+id) || file.Length < 0 || file.Length > nativeInvoicePDFLimit || file.Modified.IsZero() {
			return false
		}
	}
	for digest, raw := range state.Digests {
		artifact := "sha256:" + digest
		if !validDiscoveryDigest(artifact) {
			return false
		}
		if raw == "" {
			continue
		}
		var e nativeInvoicePDFEvent
		if len(raw) > 1024 || json.Unmarshal([]byte(raw), &e) != nil || e.Kind != nativeInvoicePDFKind ||
			e.SourceID != source || e.ScopeSHA != state.ScopeSHA || e.FileSHA != artifact ||
			e.EventID != nativePDFID(source, state.ScopeSHA, artifact) || !e.ObservedAt.After(state.FloorAt) ||
			e.ByteLength <= 0 || e.ByteLength > nativeInvoicePDFLimit {
			return false
		}
		compact, err := json.Marshal(e)
		if err != nil || string(compact) != raw {
			return false
		}
	}
	return true
}

func nativePDFDirectDirectory(dir string) bool {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !nativePDFRegularPath(info) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(dir)
	return err == nil && strings.EqualFold(dir, resolved)
}

func nativePDFScope(dir string) string {
	return "sha256:" + lifecycleHash([]byte("patris-zan-pdf-folder\x00"+strings.ToLower(filepath.ToSlash(dir))))
}

func nativePDFEnrollment(settings *updateout.LifecycleStreamConfig) (string, bool, error) {
	if settings == nil || (settings.NativeInvoicePDFDirectory == "" && settings.NativeInvoicePDFScopeSHA == "") {
		return "", false, nil
	}
	dir := settings.NativeInvoicePDFDirectory
	if !settings.Enabled || !filepath.IsAbs(dir) || dir != filepath.Clean(dir) ||
		!nativePDFLocalVolume(dir) || settings.NativeInvoicePDFScopeSHA != nativePDFScope(dir) {
		return "", false, errNativeInvoicePDF
	}
	return dir, true, nil
}

func (s *Server) registerNativeInvoicePDFWatch(fw *watcher.FileWatcher, delay time.Duration) (string, error) {
	dir, enabled, err := nativePDFEnrollment(s.Config().SendUpdates.LifecycleStream)
	if !enabled {
		return "", err
	}
	o := s.sourceDeliveryOutbox
	if o == nil || !nativePDFDirectDirectory(dir) {
		return "", errNativeInvoicePDF
	}
	spool := filepath.Join(filepath.Dir(o.path), "native-invoice-pdf-custody")
	if strings.EqualFold(filepath.Clean(spool), dir) || ensurePrivateNativePDFDirectory(spool) != nil {
		return "", errNativeInvoicePDF
	}
	if err := fw.WatchDirectoryEvents(dir, ".pdf", func(_ watcher.Event) error {
		return o.observeNativeInvoicePDFs(dir, spool)
	}, max(delay, nativeInvoicePDFQuiet)); err != nil {
		return "", errNativeInvoicePDF
	}
	o.setNativeInvoicePDFWatchState("initializing")
	return dir, nil
}

func (o *sourceDeliveryOutbox) setNativeInvoicePDFWatchState(state string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	o.nativeInvoicePDFWatchState = state
	o.mu.Unlock()
}

func readNativePDF(path string) ([]byte, os.FileInfo, error) {
	return readNativePDFWithLinkPolicy(path, false)
}

func readNativePDFWithLinkPolicy(path string, allowArchivedLinks bool) ([]byte, os.FileInfo, error) {
	before, err := os.Lstat(path)
	if err != nil || !before.Mode().IsRegular() || !nativePDFRegularPath(before) ||
		before.Size() < 0 || before.Size() > nativeInvoicePDFLimit {
		return nil, nil, errNativeInvoicePDF
	}
	f, err := openNativePDFStableWithLinkPolicy(path, allowArchivedLinks)
	if err != nil {
		if errors.Is(err, errNativeInvoicePDFLinked) {
			return nil, nil, errNativeInvoicePDFLinked
		}
		return nil, nil, errNativeInvoicePDF
	}
	defer f.Close()
	start, err := f.Stat()
	if err != nil || !os.SameFile(before, start) {
		return nil, nil, errNativeInvoicePDF
	}
	body, err := io.ReadAll(io.LimitReader(f, nativeInvoicePDFLimit+1))
	finish, statErr := f.Stat()
	named, nameErr := os.Lstat(path)
	if err != nil || statErr != nil || nameErr != nil || !os.SameFile(start, named) || !nativePDFRegularPath(named) ||
		start.Size() != int64(len(body)) || start.Size() != finish.Size() || start.Size() != named.Size() ||
		!start.ModTime().Equal(finish.ModTime()) || !start.ModTime().Equal(named.ModTime()) {
		return nil, nil, errNativeInvoicePDF
	}
	return body, start, nil
}

// This establishes closed container readiness only, not a document-number
// match or PDF authenticity. A separately qualified reader owns page checks.
func completeNativePDF(body []byte) bool {
	return len(body) >= 24 && bytes.HasPrefix(body, []byte("%PDF-")) &&
		bytes.HasSuffix(bytes.TrimRight(body, " \t\r\n\x00"), []byte("%%EOF"))
}

func storeNativePDF(spool, artifact string, body []byte) error {
	if artifact != "sha256:"+lifecycleHash(body) || !nativePDFDirectDirectory(spool) || !nativePDFPrivate(spool, true) {
		return errNativeInvoicePDF
	}
	target := filepath.Join(spool, strings.TrimPrefix(artifact, "sha256:")+".pdf")
	if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
		staged, err := os.CreateTemp(spool, ".native-pdf-*.tmp")
		if err != nil {
			return errNativeInvoicePDF
		}
		defer os.Remove(staged.Name())
		n, writeErr := staged.Write(body)
		syncErr := staged.Sync()
		closeErr := staged.Close()
		if n != len(body) || writeErr != nil || syncErr != nil || closeErr != nil || !nativePDFPrivate(staged.Name(), false) ||
			finishNewNativePDF(staged.Name(), target) != nil {
			return errNativeInvoicePDF
		}
	} else if err != nil {
		return errNativeInvoicePDF
	}
	if !nativePDFPrivate(target, false) {
		return errNativeInvoicePDF
	}
	retained, _, err := readNativePDF(target)
	if err != nil || int64(len(retained)) != int64(len(body)) || artifact != "sha256:"+lifecycleHash(retained) {
		return errNativeInvoicePDF
	}
	return nil
}

// Existing watcher serializes directory callbacks. Expensive IO runs outside
// the outbox lock; commit merges only the PDF member into the latest V4
// state and does not roll back simultaneous catalog/order changes.
func (o *sourceDeliveryOutbox) observeNativeInvoicePDFs(dir, spool string) error {
	o.mu.Lock()
	j := o.productCreations
	if j == nil || j.state.Schema != sourceProductCreationLinkSchema || j.state.Stream == nil {
		o.nativeInvoicePDFWatchState = "custody_pending"
		o.mu.Unlock()
		return errNativeInvoicePDF
	}
	source, previous := j.state.SourceID, j.state.NativeInvoicePDFs
	o.mu.Unlock()
	scope := nativePDFScope(dir)
	if (previous != nil && previous.ScopeSHA != scope) || !nativePDFDirectDirectory(dir) {
		o.setNativeInvoicePDFWatchState("scope_refused")
		return errNativeInvoicePDF
	}
	next, pending, changed, err := scanNativeInvoicePDFs(dir, spool, source, scope, previous, time.Now().UTC())
	if err != nil {
		o.setNativeInvoicePDFWatchState("custody_pending")
		return errNativeInvoicePDF
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.productCreations != j || j.state.NativeInvoicePDFs != previous {
		o.nativeInvoicePDFWatchState = "custody_pending"
		return errNativeInvoicePDF
	}
	if changed {
		candidate := j.state
		candidate.NativeInvoicePDFs = next
		if j.persist(candidate) != nil {
			o.nativeInvoicePDFWatchState = "custody_pending"
			return errNativeInvoicePDF
		}
	}
	if pending {
		o.nativeInvoicePDFWatchState = "write_pending"
		return errNativeInvoicePDF
	}
	o.nativeInvoicePDFWatchState = "ready"
	return nil
}

func scanNativeInvoicePDFs(dir, spool, source, scope string, previous *nativeInvoicePDFState, now time.Time) (*nativeInvoicePDFState, bool, bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) > 2*nativeInvoicePDFEntries {
		return nil, false, false, errNativeInvoicePDF
	}
	next := &nativeInvoicePDFState{scope, now, map[string]nativeInvoicePDFFile{}, map[string]string{}}
	if previous != nil {
		next.FloorAt, next.Files, next.Digests = previous.FloorAt, maps.Clone(previous.Files), maps.Clone(previous.Digests)
	}
	pending, changed, budget := false, previous == nil, int64(nativeInvoicePDFScanBytes)
	for _, entry := range entries {
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".pdf") || entry.IsDir() {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			pending = true
			continue
		}
		if !info.Mode().IsRegular() || !nativePDFRegularPath(info) || info.Size() > nativeInvoicePDFLimit {
			continue
		}
		id := lifecycleHash([]byte(strings.ToLower(entry.Name())))
		marker := nativeInvoicePDFFile{info.Size(), info.ModTime().UTC()}
		prior, seen := next.Files[id]
		if seen && marker == prior {
			continue
		}
		if now.Sub(marker.Modified) < nativeInvoicePDFQuiet {
			pending = true
			continue
		}
		budget -= info.Size()
		if budget < 0 {
			return nil, false, false, errNativeInvoicePDF
		}
		path := filepath.Join(dir, entry.Name())
		body, stable, err := readNativePDFWithLinkPolicy(path, previous == nil)
		linked := errors.Is(err, errNativeInvoicePDFLinked)
		if linked {
			// A confirmed alias may be hashed only for suppression. Do
			// not retain its bytes or let a renamed/copy alias remint it.
			body, stable, err = readNativePDFWithLinkPolicy(path, true)
		}
		if err != nil || marker.Length != stable.Size() || !marker.Modified.Equal(stable.ModTime()) {
			pending = true
			continue
		}
		digest := lifecycleHash(body)
		artifact := "sha256:" + digest
		_, known := next.Digests[digest]
		ready := previous != nil && !linked && !seen && !known && marker.Modified.After(next.FloorAt) && now.After(next.FloorAt)
		if ready && !completeNativePDF(body) {
			// A later write/rename can finish this file. Do not bind its
			// name permanently to an incomplete prospective container.
			continue
		}
		if ready {
			if ensurePrivateNativePDFDirectory(spool) != nil || storeNativePDF(spool, artifact, body) != nil {
				pending = true
				continue
			}
			e := nativeInvoicePDFEvent{nativeInvoicePDFKind, nativePDFID(source, scope, artifact), source, scope, artifact, marker.Length, now}
			raw, err := json.Marshal(e)
			if err != nil {
				return nil, false, false, errNativeInvoicePDF
			}
			next.Digests[digest] = string(raw)
		} else if !known {
			next.Digests[digest] = ""
		}
		next.Files[id], changed = marker, true
		if len(next.Files) > nativeInvoicePDFEntries || len(next.Digests) > nativeInvoicePDFEntries {
			return nil, false, false, errNativeInvoicePDF
		}
	}
	if previous == nil && pending {
		// Avoid blessing an inaccessible historical file as newly created
		// once its writer releases it.
		return nil, true, false, nil
	}
	return next, pending, changed, nil
}
