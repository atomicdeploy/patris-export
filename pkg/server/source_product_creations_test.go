package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/watcher"
)

func TestSourceProductCreationsIdentityVectors(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "testdata", "product-creation-identity-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	var vectors []struct {
		SourceID    string `json:"source_id"`
		Dataset     string `json:"dataset"`
		ProductCode string `json:"product_code"`
		TupleJSON   string `json:"tuple_json"`
		EventID     string `json:"event_id"`
	}
	if err := json.Unmarshal(data, &vectors); err != nil || len(vectors) != 2 {
		t.Fatalf("expected the two shared identity vectors, read %d: %v", len(vectors), err)
	}
	for _, vector := range vectors {
		encoded, err := json.Marshal([4]string{"product.created", vector.SourceID, vector.Dataset, vector.ProductCode})
		if err != nil || string(encoded) != vector.TupleJSON {
			t.Fatalf("identity tuple bytes = %s, want %s: %v", encoded, vector.TupleJSON, err)
		}
		if got := sourceProductCreationID(vector.SourceID, vector.Dataset, vector.ProductCode); got != vector.EventID || len(got) != 64 {
			t.Fatalf("product creation ID = %q, want bare %q", got, vector.EventID)
		}
	}
}

func TestSourceProductCreationsLegacyPrefixedIDsAreHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	s, outbox, cfg := sourceDeliveryOutboxTestServer(t, path)
	enqueueSourceDeliveryOutboxTestEvent(t, outbox, cfg, sourceDeliveryOutboxTestEvent(t, []canonical.Product{{ProductCode: "A"}}))
	catalogBefore, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	legacyPath := path + ".product-creations.json"
	digest := "sha256:" + strings.Repeat("a", 64)
	legacy, err := json.Marshal(sourceProductCreationsState{
		Schema: "patris.source-product-creations/v1", SourceID: "fixture-office", Dataset: "kala.db",
		Seen: map[string]*sourceProductCreation{"baseline": nil, "000002345": {
			EventID:        "sha256:88ed991a1620c5ef9febfe7799f43952b60db4454eec07627c5cb4ba1cb88aec",
			SourceRevision: digest, SnapshotEventID: digest, ObservedAt: time.Now().UTC(),
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, legacy, 0600); err != nil {
		t.Fatal(err)
	}
	if off, err := newSourceDeliveryOutbox(s, path); err != nil || off.state.Active == nil || off.productCreations != nil {
		t.Fatalf("disabled capture did not leave the catalog outbox available: %v", err)
	}
	cfg.SendUpdates.CaptureProductCreations = true
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := newSourceDeliveryOutbox(s, path); !errors.Is(err, errSourceProductCreationsLegacyIDs) {
		t.Fatalf("expected an explicit incompatible-draft journal error, got %v", err)
	}
	for file, want := range map[string][]byte{path: catalogBefore, legacyPath: legacy} {
		if got, err := os.ReadFile(file); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("startup changed %s: %v", filepath.Base(file), err)
		}
	}
}

func TestSourceProductCreationsOutliveCatalogCoalescingAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	s, _, cfg := sourceDeliveryOutboxTestServer(t, path)
	cfg.SendUpdates.CaptureProductCreations = true
	cfg.Server.Watch = true
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	outbox, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	s.sourceDeliveryOutbox = outbox
	s.dbPath = filepath.Join(filepath.Dir(path), "kala.db")
	if err := os.WriteFile(s.dbPath, []byte("fixture source marker"), 0600); err != nil {
		t.Fatal(err)
	}
	s.excelPricing = newExcelPricingState()
	source := &canonicalProjectionTestSource{path: s.dbPath}
	s.dataSource = source
	s.rememberRuntimeConfig(cfg)
	activeWatcher := &watcher.FileWatcher{}
	if !s.installSourceWatcher(activeWatcher) {
		t.Fatal("could not install fixture watcher marker")
	}
	defer s.removeSourceWatcher(activeWatcher)
	observe := func(reason watcher.EventReason, observedAt time.Time) {
		t.Helper()
		if err := s.handleSourceWatchEvent(watcher.Event{Path: s.dbPath, Reason: reason, ObservedAt: observedAt}); err != nil {
			t.Fatal(err)
		}
	}
	old := map[string]interface{}{"Code": "100001987", "name": "existing", "ALLANBAR": 1}
	newItem := map[string]interface{}{"Code": "000002345", "name": "new-private-name", "ALLANBAR": 9}
	seedAt := time.Now().UTC().Add(-time.Second)
	source.rows = []map[string]interface{}{old}
	observe(watcher.EventStartup, seedAt)
	if journal := outbox.productCreations.state.Seen; len(journal) != 1 || journal["100001987"] != nil {
		t.Fatalf("initial baseline emitted an event: %#v", journal)
	}
	firstAt := seedAt.Add(time.Millisecond)
	source.rows = []map[string]interface{}{old, newItem}
	// An embedded client can refresh after the file changes but before the
	// debounced filesystem callback. It may advance the viewer/catalog
	// baseline, but only the watcher may capture a creation.
	if err := s.broadcastUpdateContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(outbox.productCreations.state.Seen) != 1 || outbox.state.Latest == nil {
		t.Fatal("manual refresh either captured a creation or did not advance catalog delivery")
	}
	manualLatest := outbox.state.Latest
	journalPath := outbox.productCreations.path
	outbox.productCreations.path = filepath.Join(outbox.path, "blocked-product-creations.json")
	err = s.handleSourceWatchEvent(watcher.Event{Path: s.dbPath, Reason: watcher.EventChange, ObservedAt: firstAt})
	outbox.productCreations.path = journalPath
	if !errors.Is(err, errSourceProductCreations) || outbox.state.Latest != manualLatest || len(outbox.productCreations.state.Seen) != 1 {
		t.Fatalf("failed watcher capture did not leave the observation retryable: %v", err)
	}
	observe(watcher.EventChange, firstAt)
	if outbox.state.Latest != manualLatest {
		t.Fatal("watcher duplicated the catalog delivery already queued by the refresh")
	}
	first := outbox.productCreations.state.Seen["000002345"]
	if first == nil || !first.ObservedAt.Equal(firstAt) || first.EventID != sourceProductCreationID("patris-office", "kala.db", "000002345") {
		t.Fatalf("creation was not captured exactly: %#v", first)
	}

	// An unrelated product-field update and then a removal replace the latest
	// slot. Neither can replace or retract the original creation effect.
	oldUpdated := map[string]interface{}{"Code": "100001987", "name": "existing updated", "ALLANBAR": 2}
	source.rows = []map[string]interface{}{oldUpdated}
	observe(watcher.EventChange, firstAt.Add(time.Millisecond))
	if latest := outbox.state.Latest; latest == nil || len(latest.Event.SnapshotContract.Products) != 1 || latest.Event.SnapshotContract.Products[0].ProductCode != "100001987" {
		t.Fatal("the fixture did not replace the intermediate snapshot")
	}
	disk, err := os.ReadFile(outbox.productCreations.path)
	if err != nil || strings.Contains(string(disk), "new-private-name") || strings.Contains(string(disk), "warehouse_stock") {
		t.Fatalf("journal read error or unexpected business payload: %v", err)
	}
	if diskOutbox, err := os.ReadFile(path); err != nil || strings.Contains(string(diskOutbox), "product_creations") {
		t.Fatalf("legacy outbox format changed or not readable: %v", err)
	}
	reopened, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	s.sourceDeliveryOutbox = reopened
	source.rows = []map[string]interface{}{old, newItem}
	observe(watcher.EventStartup, firstAt.Add(2*time.Millisecond))
	if seen := reopened.productCreations.state.Seen; len(seen) != 2 || seen["000002345"] == nil || *seen["000002345"] != *first || seen["100001987"] != nil {
		t.Fatalf("restart/reappearance changed immutable receipts: %#v", seen)
	}
	// Synthetic/manual outbox replays do not go through filesystem capture.
	if err := s.dispatchUpdateEvent(sourceDeliveryOutboxTestEvent(t, []canonical.Product{{ProductCode: "external-replay"}}), time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(reopened.productCreations.state.Seen) != 2 {
		t.Fatal("non-watcher snapshot entered product capture")
	}
}

func TestSourceProductCreationsPersistenceFailureAndScope(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	s, _, cfg := sourceDeliveryOutboxTestServer(t, path)
	cfg.SendUpdates.CaptureProductCreations = true
	if err := s.config.Replace(cfg); err != nil {
		t.Fatal(err)
	}
	outbox, err := newSourceDeliveryOutbox(s, path)
	if err != nil {
		t.Fatal(err)
	}
	seed := sourceDeliveryOutboxTestEvent(t, []canonical.Product{{ProductCode: "123456", Name: "fixture existing"}})
	next := sourceDeliveryOutboxTestEvent(t, []canonical.Product{{ProductCode: "123456", Name: "fixture existing"}, {ProductCode: "000123456"}})
	now := time.Now()
	if err := outbox.enqueueWithObservation(cfg, seed, now, now, true); err != nil {
		t.Fatal(err)
	}
	journal := outbox.productCreations
	journalPath := journal.path
	journal.path = filepath.Join(path, "not-a-directory")
	if err := outbox.enqueueWithObservation(cfg, next, now, now, true); !errors.Is(err, errSourceProductCreations) {
		t.Fatalf("persist failure=%v", err)
	}
	if len(journal.state.Seen) != 1 || outbox.state.Latest != nil {
		t.Fatal("failed journal write advanced the baseline or catalog queue")
	}
	journal.path = journalPath
	outbox.path = filepath.Join(path, "not-a-directory")
	if err := outbox.enqueueWithObservation(cfg, next, now, now, true); !errors.Is(err, errSourceDeliveryOutbox) {
		t.Fatalf("catalog persistence failure=%v", err)
	}
	committed, err := openSourceProductCreations(journalPath)
	if err != nil || committed.state.Seen["000123456"] == nil {
		t.Fatalf("catalog failure lost durable creation: %v", err)
	}
	outbox.path = path
	if err := outbox.enqueueWithObservation(cfg, next, now, now, true); err != nil {
		t.Fatal(err)
	}
	if journal.captured != 1 || journal.state.Seen["000123456"] == nil || journal.state.Seen["123456"] != nil {
		t.Fatal("retry lost the exact identity or stripped leading zeroes")
	}
	changedSource := *next.SnapshotContract
	changedSource.Source.Dataset = "another.db"
	if err := journal.observe(&changedSource, nil, now); !errors.Is(err, errSourceProductCreations) {
		t.Fatalf("different dataset silently rebound the journal: %v", err)
	}
	if err := os.WriteFile(journalPath, []byte(`{"schema":"bad"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := openSourceProductCreations(journalPath); !errors.Is(err, errSourceProductCreations) {
		t.Fatalf("corrupt journal reopened as a new baseline: %v", err)
	}
}

func TestSourceProductCreationsProtectNonProducts(t *testing.T) {
	journal, err := openSourceProductCreations(filepath.Join(t.TempDir(), "journal.json"))
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	snapshot := sourceDeliveryOutboxTestEvent(t, []canonical.Product{{ProductCode: "existing"}}).SnapshotContract
	if err := journal.observe(snapshot, nil, now); err != nil {
		t.Fatal(err)
	}
	snapshot.Categories = []canonical.Category{{CategoryCode: "cat"}}
	snapshot.QuarantinedCodes = []string{"quarantine"}
	snapshot.ExcludedCodes = []string{"exclude"}
	deleted := []canonical.Tombstone{{ProductCode: "removed", Deleted: true}}
	if err := journal.observe(snapshot, deleted, now); err != nil {
		t.Fatal(err)
	}
	snapshot = sourceDeliveryOutboxTestEvent(t, []canonical.Product{{ProductCode: "cat"}, {ProductCode: "quarantine"}, {ProductCode: "exclude"}, {ProductCode: "removed"}}).SnapshotContract
	if err := journal.observe(snapshot, nil, now); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"cat", "quarantine", "exclude", "removed"} {
		if creation, ok := journal.state.Seen[code]; !ok || creation != nil {
			t.Fatalf("protected code %q classified as a new product: %#v", code, creation)
		}
	}
}

func TestSourceProductCreationsRequireExplicitWatchedSource(t *testing.T) {
	s, defaultOutbox, cfg := sourceDeliveryOutboxTestServer(t, filepath.Join(t.TempDir(), "outbox.json"))
	if defaultOutbox.productCreations != nil {
		t.Fatal("creation capture was enabled by default")
	}
	enabled := cfg
	enabled.SendUpdates.CaptureProductCreations = true
	if err := ValidateEventDeliveryWatch(true, enabled); err != nil {
		t.Fatal(err)
	}
	if err := ValidateEventDeliveryWatch(false, enabled); err == nil {
		t.Fatal("capture admitted without the watcher")
	}
	if err := validateRuntimeConfigTransition(cfg, enabled, true); err == nil {
		t.Fatal("capture was enabled without a restart")
	}
	if got := preserveBrowserProtectedConfig(enabled, s.Config()); got.SendUpdates.CaptureProductCreations {
		t.Fatal("browser cfg write enabled capture")
	}
	enabled.Canonical.SourceID = ""
	if err := ValidateEventDeliveryWatch(true, enabled); err == nil {
		t.Fatal("capture admitted without a configured source namespace")
	}
}
