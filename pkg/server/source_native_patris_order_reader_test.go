package server

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/watcher"
)

func nativeOrderRaw(rec uint64, typ, factor, formal, code string) map[string]interface{} {
	return map[string]interface{}{
		"Recno": rec, "Noe": typ, "Dates": "05.09.22", "Factor": factor, "Sanad_rasmi": formal,
		"Code_name": "41", "Code_kala": code, "Total": 3.0, "Sharh": "fixture private text",
	}
}

func TestNativePatrisOrderWatcherKeepsCatalogDuringReadFailure(t *testing.T) {
	s, _, cfg, baseline, start := creationStreamFixture(t)
	o := s.sourceDeliveryOutbox
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	root := t.TempDir()
	product := filepath.Join(root, "kala.db")
	order := filepath.Join(root, "wraz.db")
	for _, f := range []string{product, order} {
		if err := os.WriteFile(f, []byte("fixture watch content"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	_, book, err := nativePatrisOrderBook(product)
	if err != nil {
		t.Fatal(err)
	}
	cfg.SendUpdates.LifecycleStream.NativeOrderBookSHA = book
	cfg.SendUpdates.LifecycleStream.NativeOrderFiscalYear = "1405"
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	fw, err := watcher.NewFileWatcher()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fw.Close() })
	productObserved := make(chan struct{}, 2)
	if err := fw.WatchEvents(product, func(watcher.Event) error {
		select {
		case productObserved <- struct{}{}:
		default:
		}
		return nil
	}, 20*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	var state atomic.Int32
	read := func(_ context.Context, path string) ([]map[string]interface{}, error) {
		if path != order {
			return nil, errNativePatrisOrderCustody
		}
		mode := state.Load()
		if mode == 0 {
			return nil, errNativePatrisOrderCustody
		}
		rows := []map[string]interface{}{nativeOrderRaw(80, "1", "12", "31", "00123"), nativeOrderRaw(81, "19", "13", "0", "00001")}
		if mode >= 2 {
			rows = append(rows, nativeOrderRaw(82, "1", "14", "32", "00124"))
		}
		return rows, nil
	}
	path, err := s.registerNativePatrisOrderWatchWithReader(fw, product, 20*time.Millisecond, read)
	if err != nil || path != order {
		t.Fatalf("watch registration %q,%v", path, err)
	}
	fw.Start()
	if err := fw.Trigger(order, watcher.EventStartup); err != nil {
		t.Fatal(err)
	}
	if err := fw.Trigger(product, watcher.EventStartup); err != nil {
		t.Fatal(err)
	}
	select {
	case <-productObserved:
	case <-time.After(3 * time.Second):
		t.Fatal("order read failure blocked existing catalog watcher")
	}
	wantState := func(state string, captures int) bool {
		o.mu.Lock()
		defer o.mu.Unlock()
		if o.nativeOrderWatchState != state {
			return false
		}
		orders := o.productCreations.state.NativeOrders
		if orders == nil {
			return state == "read_pending" && captures == 0
		}
		total := 0
		for _, x := range orders.Seen {
			if x.Reason == "captured" {
				total++
			}
		}
		return total == captures && o.productCreations.state.Stream.Tail == 0
	}
	wait := func(check func() bool) {
		t.Helper()
		limit := time.Now().Add(4 * time.Second)
		for !check() && time.Now().Before(limit) {
			time.Sleep(10 * time.Millisecond)
		}
		if !check() {
			t.Fatal("expected scoped order-watch state was not observed")
		}
	}
	wait(func() bool { return wantState("read_pending", 0) })
	state.Store(1)
	if err := fw.Trigger(order, watcher.EventOverflow); err != nil {
		t.Fatal(err)
	}
	wait(func() bool { return wantState("ready", 0) })
	state.Store(2)
	if err := os.WriteFile(order, []byte("real fixture filesystem change"), 0600); err != nil {
		t.Fatal(err)
	}
	wait(func() bool { return wantState("ready", 1) })
	if err := fw.Close(); err != nil {
		t.Fatal(err)
	}
	old := o.productCreations
	reopened, err := openSourceProductCreationsWithLifecycle(old.path, old.lifecycle)
	if err != nil || len(reopened.state.NativeOrders.Seen) != 2 {
		t.Fatalf("compatible reader failed to retain native custody: %v", err)
	}
	o.productCreations = reopened
	cfg.SendUpdates.LifecycleStream.NativeOrderBookSHA = ""
	cfg.SendUpdates.LifecycleStream.NativeOrderFiscalYear = ""
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	fw2, err := watcher.NewFileWatcher()
	if err != nil {
		t.Fatal(err)
	}
	defer fw2.Close()
	if path, err := s.registerNativePatrisOrderWatchWithReader(fw2, product, time.Millisecond, read); path != "" || err != nil ||
		len(o.productCreations.state.NativeOrders.Seen) != 2 || o.productCreations.state.Stream.Tail != 0 {
		t.Fatalf("opt-out touched custody: %v", err)
	}
}

// This opt-in root-approved check is read-only and never creates a journal,
// watches, or sends. Normal tests do not read an operational source.
func TestNativePatrisOrderReadOnlyEnrolledBookProjection(t *testing.T) {
	path := os.Getenv("PATRIS_NATIVE_ORDER_QUALIFY_DATA4")
	if path == "" {
		t.Skip("no approved native read-only book qualification")
	}
	w, book, err := nativePatrisOrderBook(path)
	if err != nil {
		t.Fatal(err)
	}
	rows, err := readNativePatrisOrderRows(t.Context(), w)
	if err != nil {
		t.Fatal(err)
	}
	scope := nativePatrisOrderScope{book, "sha256:" + lifecycleHash([]byte("qualification-only"))}
	snap, err := projectNativePatrisOrderRows(scope, "1405", rows, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("bounded native projection accepted: complete=%v rows=%d candidates=%d native_high=%d", snap.Complete, len(rows), len(snap.Candidates), snap.HighRecord)
	for _, id := range strings.Fields(os.Getenv("PATRIS_NATIVE_ORDER_QUALIFY_IDS")) {
		found := false
		for _, d := range snap.Candidates {
			if d.Document.FormalID == id && d.NativeType == "1" && !d.HasCorrection {
				found = true
				break
			}
		}
		if !found {
			t.Fatal("reported native issued document absent")
		}
	}
}
