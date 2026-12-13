package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestNativeInvoicePDFWindowsWriterMustClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "open.PDF")
	body := nativePDFFixture("writer retains handle")
	if err := os.WriteFile(path, body, 0600); err != nil {
		t.Fatal(err)
	}
	u, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(u, windows.GENERIC_WRITE, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	got, _, readErr := readNativePDF(path)
	closeErr := windows.CloseHandle(h)
	if readErr == nil || got != nil || closeErr != nil {
		t.Fatal("an open writer was treated as a finished PDF")
	}
	final, _, err := readNativePDF(path)
	if err != nil || string(final) != string(body) {
		t.Fatal("closed file did not preserve original bytes", err)
	}
}

func TestNativeInvoicePDFArchivedHardlinksNeverHoldOrNotify(t *testing.T) {
	dir := t.TempDir()
	spool := filepath.Join(t.TempDir(), "priv")
	now := time.Now().UTC()
	historical := nativePDFFixture("previous stable multi-link document")
	old := filepath.Join(dir, "previous.pdf")
	putNativePDFFixture(t, old, historical, now.Add(-time.Hour))
	if err := os.Link(old, filepath.Join(dir, "old alias.pdf")); err != nil {
		t.Fatal(err)
	}
	scope := nativePDFScope(dir)
	floor, pending, changed, err := scanNativeInvoicePDFs(dir, spool, "fixture-office", scope, nil, now)
	if err != nil || pending || !changed || len(floor.Files) != 2 || len(floor.Digests) != 1 || floor.Digests[lifecycleHash(historical)] != "" {
		t.Fatal("archived hardlinks prevented the silent baseline or were advertised", err)
	}
	linkRaw := nativePDFFixture("external hardlink with post-floor timestamp")
	outside := filepath.Join(t.TempDir(), "outside.pdf")
	putNativePDFFixture(t, outside, linkRaw, now.Add(time.Second))
	if err := os.Link(outside, filepath.Join(dir, "new alias.pdf")); err != nil {
		t.Fatal(err)
	}
	newRaw := nativePDFFixture("genuinely new single link")
	putNativePDFFixture(t, filepath.Join(dir, "new.pdf"), newRaw, now.Add(time.Second))
	next, pending, _, err := scanNativeInvoicePDFs(dir, spool, "fixture-office", scope, floor, now.Add(3*time.Second))
	if err != nil || pending || next.Digests[lifecycleHash(linkRaw)] != "" || next.Digests[lifecycleHash(newRaw)] == "" {
		t.Fatal("linked alias escaped or held an unrelated legitimate PDF", err)
	}
	aliasHash := lifecycleHash(linkRaw)
	if _, ok := next.Digests[aliasHash]; !ok {
		t.Fatal("stable linked alias was not recorded for suppression")
	}
	if _, err := os.Stat(filepath.Join(spool, aliasHash+".pdf")); !os.IsNotExist(err) {
		t.Fatal("linked alias bytes were copied into custody")
	}
}
