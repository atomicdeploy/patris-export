package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/watcher"
)

func nativePDFFixture(label string) []byte {
	return []byte("%PDF-1.4\n% isolated container fixture " + label + "\n%%EOF\n")
}

func putNativePDFFixture(t *testing.T, path string, body []byte, at time.Time) {
	t.Helper()
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

func TestNativeInvoicePDFSilentBaselineAndRenameDedupe(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "zan")
	spool := filepath.Join(root, "custody")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	old := nativePDFFixture("baseline")
	putNativePDFFixture(t, filepath.Join(dir, "prior invoice.pdf"), old, now.Add(-time.Hour))
	scope := nativePDFScope(dir)
	first, pending, changed, err := scanNativeInvoicePDFs(dir, spool, "fixture-office", scope, nil, now)
	if err != nil || pending || !changed || len(first.Digests) != 1 || first.Digests[lifecycleHash(old)] != "" {
		t.Fatal("baseline was not silent", err)
	}
	if _, err := os.Lstat(spool); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("historical bytes were copied")
	}
	if err := os.Rename(filepath.Join(dir, "prior invoice.pdf"), filepath.Join(dir, "renamed copy.PDF")); err != nil {
		t.Fatal(err)
	}
	fresh := nativePDFFixture("exact new bytes")
	staging := filepath.Join(dir, "pending.tmp")
	putNativePDFFixture(t, staging, fresh, now.Add(time.Second))
	if err := os.Rename(staging, filepath.Join(dir, "untrusted-number.pdf")); err != nil {
		t.Fatal(err)
	}
	incomplete := []byte("%PDF-1.4\nnever complete, no final marker")
	putNativePDFFixture(t, filepath.Join(dir, "incomplete.pdf"), incomplete, now.Add(time.Second))
	next, pending, changed, err := scanNativeInvoicePDFs(dir, spool, "fixture-office", scope, first, now.Add(3*time.Second))
	if err != nil || pending || !changed || len(next.Digests) != 2 || !next.valid("fixture-office") {
		t.Fatal("new PDF not durably qualified", err)
	}
	want := lifecycleHash(fresh)
	var e nativeInvoicePDFEvent
	if raw := next.Digests[want]; json.Unmarshal([]byte(raw), &e) != nil || e.FileSHA != "sha256:"+want ||
		e.EventID != nativePDFID("fixture-office", scope, "sha256:"+want) ||
		bytes.Contains([]byte(raw), []byte("untrusted-number")) || bytes.Contains([]byte(raw), []byte("document")) {
		t.Fatal("unverified business identity escaped into the artifact event")
	}
	retained, err := os.ReadFile(filepath.Join(spool, strings.TrimPrefix(want, "sha256:")+".pdf"))
	if err != nil || !bytes.Equal(retained, fresh) || !nativePDFPrivate(spool, true) ||
		!nativePDFPrivate(filepath.Join(spool, strings.TrimPrefix(want, "sha256:")+".pdf"), false) {
		t.Fatal("original not in scoped private custody", err)
	}
	// Reused filenames, old copies and no-op scans cannot generate a ready
	// receipt, even when the watcher runs startup or overflow recovery.
	putNativePDFFixture(t, filepath.Join(dir, "renamed copy.PDF"), nativePDFFixture("old-name-overwrite"), now.Add(4*time.Second))
	reopened, _, _, err := scanNativeInvoicePDFs(dir, spool, "fixture-office", scope, next, now.Add(6*time.Second))
	if err != nil || reopened.Digests[want] != next.Digests[want] || reopened.FloorAt != first.FloorAt || len(reopened.Digests) != 3 {
		t.Fatal("reopen changed exact readiness or silent original floor", err)
	}
	for hash, raw := range reopened.Digests {
		if hash != want && raw != "" {
			t.Fatal("historical digest became a ready event")
		}
	}
}

func TestNativeInvoicePDFExistingWatcherAndJournal(t *testing.T) {
	s, path, cfg, baseline, start := creationStreamFixture(t)
	root := t.TempDir()
	dir := filepath.Join(root, "zan")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	cfg.SendUpdates.LifecycleStream.NativeInvoicePDFDirectory = dir
	cfg.SendUpdates.LifecycleStream.NativeInvoicePDFScopeSHA = nativePDFScope(dir)
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	o, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	s.sourceDeliveryOutbox = o
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	fw, err := watcher.NewFileWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer fw.Close()
	var catalogEvents atomic.Uint64
	catalog := filepath.Join(root, "fixture.db")
	putNativePDFFixture(t, catalog, []byte("initial catalog"), time.Now())
	if err := fw.WatchEvents(catalog, func(watcher.Event) error { catalogEvents.Add(1); return nil }, 20*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	scope, err := s.registerNativeInvoicePDFWatch(fw, 0)
	if err != nil || scope != dir {
		t.Fatal("exact optional PDF folder registration failed", err)
	}
	fw.Start()
	if err := fw.Trigger(dir, watcher.EventStartup); err != nil {
		t.Fatal(err)
	}
	wait := func(check func() bool) {
		t.Helper()
		until := time.Now().Add(5 * time.Second)
		for !check() {
			if time.Now().After(until) {
				t.Fatal("existing watcher did not settle expected durable event")
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	wait(func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		return o.productCreations.state.NativeInvoicePDFs != nil
	})
	body := nativePDFFixture("actual rename in private scratch")
	temporary := filepath.Join(dir, "print.tmp")
	putNativePDFFixture(t, temporary, body, time.Now())
	if err := os.Rename(temporary, filepath.Join(dir, "closed.PDF")); err != nil {
		t.Fatal(err)
	}
	putNativePDFFixture(t, catalog, []byte("next catalog"), time.Now())
	want := lifecycleHash(body)
	wait(func() bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		state := o.productCreations.state.NativeInvoicePDFs
		return state != nil && state.Digests[want] != "" && catalogEvents.Load() > 0
	})
	fw.WaitCallbacks()
	reopened, err := newSourceDeliveryOutbox(s, path)
	if err != nil || reopened.productCreations.state.NativeInvoicePDFs.Digests[want] == "" ||
		reopened.productCreations.state.Stream.Tail != 0 || reopened.productCreations.state.Stream.Acked != 0 {
		t.Fatal("PDF readiness was not persisted without touching shared order/product cursors", err)
	}
}
