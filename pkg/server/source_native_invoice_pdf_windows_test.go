package server

import (
	"os"
	"path/filepath"
	"testing"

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
