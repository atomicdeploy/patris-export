package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func storeFor(t *testing.T, name string) *Store {
	t.Helper()
	store, err := Open(name)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func writeFixture(t *testing.T, dir, name string, value []byte) {
	t.Helper()
	filename := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(filename), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filename, value, 0600); err != nil {
		t.Fatal(err)
	}
}

func readFixture(t *testing.T, dir, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func captureFixture(t *testing.T, store *Store, options CaptureOptions, now time.Time) []Result {
	t.Helper()
	result, err := store.capture(t.Context(), options, func(context.Context) ProcessState { return Closed }, func() time.Time { return now })
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestCaptureRestoreRevisionsAndScope(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, "patris")
	history := filepath.Join(project, "backup_p")
	store := storeFor(t, filepath.Join(dir, "vault"))
	writeFixture(t, project, "data1/Company.INF", []byte("synthetic company bytes\r\n"))
	writeFixture(t, project, "data1/catalog.db", []byte("abc"))
	writeFixture(t, project, "data1/old-index.px", []byte("index"))
	writeFixture(t, project, "data2/private.db", []byte("excluded"))
	writeFixture(t, project, "app.exe", []byte("synthetic application"))
	writeFixture(t, history, "history.bak", []byte("archive"))
	if err := os.MkdirAll(filepath.Join(project, "data1/empty"), 0700); err != nil {
		t.Fatal(err)
	}

	opts := CaptureOptions{ProjectRoot: project, BackupPRoot: history, Selection: Selection{Accounts: []string{"DATA1"}}, Trigger: "external"}
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	full := captureFixture(t, store, opts, clock)
	if len(full) != 2 || full[0].Kind != "full" || full[1].Scope != BackupP {
		t.Fatalf("full capture: %+v", full)
	}
	initial, err := store.Read(Project, full[0].Revision)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(initial.Accounts, []Account{{"data1", "data1/Company.INF"}}) || initial.PatrisStart != Closed ||
		initial.PatrisEnd != Closed || initial.Trigger != "external" {
		t.Fatalf("initial metadata: %+v", initial)
	}
	a := filepath.Join(project, "data1/catalog.db")
	stat, err := os.Stat(a)
	if err != nil {
		t.Fatal(err)
	}
	later := stat.ModTime().Add(time.Hour)
	if err := os.Chtimes(a, later, later); err != nil {
		t.Fatal(err)
	}
	repeated := captureFixture(t, store, opts, clock)
	if !repeated[0].Reused || repeated[0].Revision != full[0].Revision {
		t.Fatalf("timestamp-only capture: %+v", repeated)
	}
	writeFixture(t, project, "data1/catalog.db", []byte("def"))
	if err := os.Chtimes(a, later, later); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(project, "data1/old-index.px")); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, project, "data1/new-index.px", []byte("new"))
	delta := captureFixture(t, store, opts, clock)
	changed, err := store.Read(Project, delta[0].Revision)
	if err != nil {
		t.Fatal(err)
	}
	if changed.Kind != "delta" || changed.Parent != initial.ID ||
		!slices.Equal(changed.Changes.Modified, []string{"data1/catalog.db"}) ||
		!slices.Equal(changed.Changes.Added, []string{"data1/new-index.px"}) ||
		!slices.Equal(changed.Changes.Removed, []string{"data1/old-index.px"}) ||
		!delta[1].Reused {
		t.Fatalf("change classification: %+v", changed)
	}
	restored := filepath.Join(dir, "restored")
	if err := store.Restore(t.Context(), Project, changed.ID, restored, nil); err != nil {
		t.Fatal(err)
	}
	if string(readFixture(t, restored, "data1/catalog.db")) != "def" ||
		string(readFixture(t, restored, "data1/Company.INF")) != "synthetic company bytes\r\n" ||
		string(readFixture(t, restored, "data1/new-index.px")) != "new" {
		t.Fatal("restored bytes differ")
	}
	for _, omitted := range []string{"data2", BackupP, "data1/old-index.px"} {
		if _, err := os.Stat(filepath.Join(restored, omitted)); !os.IsNotExist(err) {
			t.Fatalf("%s unexpectedly restored: %v", omitted, err)
		}
	}
	if info, err := os.Stat(filepath.Join(restored, "data1/empty")); err != nil || !info.IsDir() {
		t.Fatalf("empty directory missing: %v", err)
	}
	if err := store.Restore(t.Context(), Project, changed.ID, restored, nil); !os.IsExist(err) {
		t.Fatalf("restore over existing directory: %v", err)
	}
	if err := store.Restore(t.Context(), BackupP, delta[1].Revision, filepath.Join(dir, "restored-backup-p"), nil); err != nil {
		t.Fatal(err)
	}
	if string(readFixture(t, filepath.Join(dir, "restored-backup-p"), "history.bak")) != "archive" {
		t.Fatal("backup_p bytes differ")
	}

	opts.Full = true
	snapshot := captureFixture(t, store, opts, clock)
	standalone, err := store.Read(Project, snapshot[0].Revision)
	if err != nil {
		t.Fatal(err)
	}
	if standalone.Kind != "full" || standalone.Parent != "" {
		t.Fatalf("snapshot: %+v", standalone)
	}
	if err := store.Archive(t.Context(), Project, standalone.ID, filepath.Join(dir, "snapshot.tar.gz"), nil); err != nil {
		t.Fatal(err)
	}

	// Changing the account selection opens a new chain without describing files from the old scope.
	opts.Selection = Selection{Accounts: []string{"data2"}}
	isolated := captureFixture(t, store, opts, clock)
	second, err := store.Read(Project, isolated[0].Revision)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Changes.Removed) != 0 || !slices.Equal(second.Accounts, []Account{{Name: "data2"}}) {
		t.Fatalf("account isolation: %+v", second)
	}
	opts.Selection = Selection{All: true}
	all := captureFixture(t, store, opts, clock)
	both, err := store.Read(Project, all[0].Revision)
	if err != nil || len(both.Accounts) != 2 {
		t.Fatalf("all accounts: %+v, %v", both.Accounts, err)
	}
}

func TestCaptureRejectsMovingOrUnconfirmedSource(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	writeFixture(t, project, "data1/item.db", []byte("one"))
	store := storeFor(t, filepath.Join(dir, "vault"))
	opts := CaptureOptions{ProjectRoot: project, Selection: Selection{All: true}}
	for _, state := range []ProcessState{Running, Unknown} {
		if _, err := store.capture(t.Context(), opts, func(context.Context) ProcessState { return state }, time.Now); err == nil {
			t.Fatalf("captured with Patris state %s", state)
		}
	}
	probes := 0
	if _, err := store.capture(t.Context(), opts, func(context.Context) ProcessState {
		probes++
		if probes == 1 {
			return Closed
		}
		return Running
	}, time.Now); err == nil {
		t.Fatal("captured after Patris reopened")
	}

	mutated := false
	opts.Progress = func(event Progress) {
		if !mutated && event.Phase == "compress" && event.Items == event.TotalItems {
			mutated = true
			writeFixture(t, project, "data1/late.db", []byte("two"))
		}
	}
	if _, err := store.capture(t.Context(), opts, func(context.Context) ProcessState { return Closed }, time.Now); err == nil || !mutated {
		t.Fatalf("source drift not rejected: %v", err)
	}
	if ids, err := store.List(Project); err != nil || len(ids) != 0 {
		t.Fatalf("unverified revision published: %v, %v", ids, err)
	}
	opts.Progress = nil
	opts.Selection = Selection{Accounts: []string{"data9"}}
	if _, err := store.capture(t.Context(), opts, func(context.Context) ProcessState { return Closed }, time.Now); err == nil {
		t.Fatal("accepted nonexistent selected account")
	}
	nested := storeFor(t, filepath.Join(project, "inside"))
	opts.Selection = Selection{All: true}
	if _, err := nested.capture(t.Context(), opts, func(context.Context) ProcessState { return Closed }, time.Now); err == nil {
		t.Fatal("accepted repository inside source")
	}
}

func TestScheduledCheckpoints(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	store := storeFor(t, filepath.Join(dir, "vault"))
	opts := CaptureOptions{ProjectRoot: project, Selection: Selection{All: true}, Trigger: "scheduled"}
	tick := func(date, data string, weekly bool) Result {
		t.Helper()
		day, err := time.Parse("2006-01-02", date)
		if err != nil {
			t.Fatal(err)
		}
		writeFixture(t, project, "data1/data", []byte(data))
		slot := NewScheduleSlot(day, weekly)
		opts.Schedule = &slot
		return captureFixture(t, store, opts, day)[0]
	}
	if got := tick("2026-12-01", "full", true); got.Kind != "full" || got.Reused {
		t.Fatalf("monthly check: %+v", got)
	}
	delta := tick("2026-12-02", "delta", true)
	if delta.Kind != "delta" || delta.Reused {
		t.Fatalf("daily check: %+v", delta)
	}
	if got := tick("2026-12-02", "later change", true); !got.Reused || got.Revision != delta.Revision {
		t.Fatalf("duplicate slot: %+v", got)
	}
	weekly := tick("2026-12-07", "weekly", true)
	if weekly.Kind != "full" || weekly.Reused {
		t.Fatalf("weekly check: %+v", weekly)
	}
	if got := tick("2027-01-04", "weekly", true); got.Revision != weekly.Revision || !got.Reused || got.Schedule.Year != "2027" {
		t.Fatalf("unchanged first January checkpoint: %+v", got)
	}
}

func TestPartialTransferResumesAndRestores(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, "project")
	store := storeFor(t, filepath.Join(dir, "vault"))
	other := storeFor(t, filepath.Join(dir, "second"))
	data := make([]byte, partSize+1024)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	writeFixture(t, project, "data1/large.db", data)
	opts := CaptureOptions{ProjectRoot: project, Selection: Selection{All: true}}
	full := captureFixture(t, store, opts, time.Now())[0]
	writeFixture(t, project, "data1/small", []byte("new delta"))
	delta := captureFixture(t, store, opts, time.Now())[0]
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	dest := Endpoint{Directory: other.dir}
	err := store.SendOnce(ctx, Project, delta.Revision, dest, func(event Progress) {
		if event.Items == 1 {
			cancel()
		}
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("transfer interruption: %v", err)
	}
	if ids, err := other.List(Project); err != nil || len(ids) != 0 {
		t.Fatalf("partial transfer published a manifest: %v, %v", ids, err)
	}
	var progress Progress
	if err := store.SendOnce(t.Context(), Project, delta.Revision, dest, func(event Progress) { progress = event }); err != nil {
		t.Fatal(err)
	}
	if progress.ReusedBytes < partSize || progress.Bytes != progress.TotalBytes || progress.Items != progress.TotalItems {
		t.Fatalf("resume did not reuse the completed part: %+v", progress)
	}
	if err := store.SendOnce(t.Context(), Project, delta.Revision, dest, func(Progress) { t.Error("verified delivery should be skipped") }); err != nil {
		t.Fatal(err)
	}
	fresh := storeFor(t, filepath.Join(dir, "fresh"))
	ids, err := fresh.RemoteList(t.Context(), Project, dest)
	if err != nil || !slices.Equal(ids, []string{full.Revision, delta.Revision}) {
		t.Fatalf("discover revisions: %v %v", ids, err)
	}
	if err := fresh.Fetch(t.Context(), Project, delta.Revision, dest, nil); err != nil {
		t.Fatal(err)
	}
	restore := filepath.Join(dir, "restore")
	if err := fresh.Restore(t.Context(), Project, delta.Revision, restore, nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(readFixture(t, restore, "data1/large.db"), data) ||
		string(readFixture(t, restore, "data1/small")) != "new delta" {
		t.Fatal("round-trip bytes differ")
	}

	original, err := fresh.Read(Project, full.Revision)
	if err != nil {
		t.Fatal(err)
	}
	writeFixture(t, fresh.dir, partPath(original.Parts[0]), []byte("corrupt"))
	target := filepath.Join(dir, "corrupt-restore")
	if err := fresh.Restore(t.Context(), Project, delta.Revision, target, nil); err == nil {
		t.Fatal("accepted damaged part")
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("failed restore left a directory: %v", err)
	}
}

func TestRcloneEncryptedRepository(t *testing.T) {
	binary := os.Getenv("PATRIS_BACKUP_TEST_RCLONE")
	if binary == "" {
		t.Skip("set PATRIS_BACKUP_TEST_RCLONE to exercise the rclone transport")
	}
	root := t.TempDir()
	provider := filepath.Join(root, "provider")
	if err := os.Mkdir(provider, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("RCLONE_CONFIG", filepath.Join(root, "rclone.conf"))
	t.Setenv("RCLONE_CONFIG_FIXTURE_TYPE", "alias")
	t.Setenv("RCLONE_CONFIG_FIXTURE_REMOTE", provider)
	t.Setenv("RCLONE_CONFIG_CIPHER_TYPE", "crypt")
	t.Setenv("RCLONE_CONFIG_CIPHER_REMOTE", "fixture:")
	output, err := exec.CommandContext(t.Context(), binary, "obscure", rand.Text()).Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("RCLONE_CONFIG_CIPHER_PASSWORD", strings.TrimSpace(string(output)))
	source := filepath.Join(root, "project")
	store := storeFor(t, filepath.Join(root, "vault"))
	writeFixture(t, source, "data1/company.inf", []byte("synthetic company info"))
	first := captureFixture(t, store, CaptureOptions{ProjectRoot: source, Selection: Selection{All: true}}, time.Now())[0]
	endpoint := Endpoint{Remote: "cipher:archives", Binary: binary}
	if err := store.Send(t.Context(), Project, first.Revision, endpoint, nil); err != nil {
		t.Fatal(err)
	}
	var retry Progress
	if err := store.Send(t.Context(), Project, first.Revision, endpoint, func(event Progress) { retry = event }); err != nil {
		t.Fatal(err)
	}
	if retry.ReusedBytes == 0 || retry.ReusedBytes != retry.TotalBytes {
		t.Fatalf("rclone retry resent objects: %+v", retry)
	}
	recovered := storeFor(t, filepath.Join(root, "empty"))
	ids, err := recovered.RemoteList(t.Context(), Project, endpoint)
	if err != nil || !slices.Equal(ids, []string{first.Revision}) {
		t.Fatalf("encrypted listing: %v, %v", ids, err)
	}
	if err := recovered.Fetch(t.Context(), Project, first.Revision, endpoint, nil); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(root, "restored")
	if err := recovered.Restore(t.Context(), Project, first.Revision, restored, nil); err != nil {
		t.Fatal(err)
	}
	if string(readFixture(t, restored, "data1/company.inf")) != "synthetic company info" {
		t.Fatal("rclone restore differs")
	}
}
