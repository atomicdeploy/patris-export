package server

import (
	"bytes"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func nativeOrderFixtureScope() nativePatrisOrderScope {
	return nativePatrisOrderScope{"sha256:" + lifecycleHash([]byte("fixture authorized book")), "sha256:" + lifecycleHash([]byte("fixture fiscal epoch"))}
}

func nativeOrderFixtureDoc(formal, factor, status string, first, last uint64, revised bool) nativePatrisOrderCandidate {
	return nativePatrisOrderCandidate{
		Document:   nativePatrisOrderDocument{formal, factor, "1405-06-31"},
		NativeType: status, FirstRecord: first, LastRecord: last, HasCorrection: revised,
		Revision: "sha256:" + lifecycleHash([]byte("fixture exact row revision")),
	}
}

func TestNativePatrisOrderCustodyQuietSeedRestartAndExactFirstBytes(t *testing.T) {
	s, _, cfg, baseline, start := creationStreamFixture(t)
	o := s.sourceDeliveryOutbox
	observeCreationStreamFixture(t, o, cfg, baseline, start)
	j := o.productCreations
	path, binding := j.path, j.lifecycle
	firstBytes, err := os.ReadFile(path)
	if err != nil || bytes.Contains(firstBytes, []byte("native_orders")) {
		t.Fatalf("ordinary V4 state is not default-off: %v", err)
	}
	scope := nativeOrderFixtureScope()
	historical := nativeOrderFixtureDoc("9001", "101", "1", 50, 80, true)
	preinvoice := nativeOrderFixtureDoc("0", "102", "19", 81, 81, false)
	cancelled := nativeOrderFixtureDoc("9002", "103", "-1", 82, 82, false)
	seed := nativePatrisOrderSnapshot{scope, true, start, 100, []nativePatrisOrderCandidate{historical, preinvoice, cancelled}}
	if n, err := o.recordNativePatrisOrders(scope, seed, true); n != 0 || err != nil {
		t.Fatalf("silent seed got %d,%v", n, err)
	}
	if len(j.state.NativeOrders.Seen) != 2 || j.state.Stream.Tail != 0 {
		t.Fatal("baseline did not reserve exactly the historical document identities")
	}
	restart := func() {
		t.Helper()
		var err error
		j, err = openSourceProductCreationsWithLifecycle(path, binding)
		if err != nil {
			t.Fatal(err)
		}
		o.productCreations = j
	}
	restart()
	d := nativeOrderFixtureDoc("9003", "102", "1", 104, 106, false)
	// An unrelated late correction and a previously unseen old document
	// are not creations and do not block genuine later issuance.
	late := nativeOrderFixtureDoc("9004", "104", "1", 107, 108, true)
	old := nativeOrderFixtureDoc("9005", "105", "1", 33, 37, false)
	second := nativePatrisOrderSnapshot{scope, true, start.Add(time.Second), 108, []nativePatrisOrderCandidate{late, old, historical, d}}
	if n, err := o.recordNativePatrisOrders(scope, second, false); n != 1 || err != nil {
		t.Fatalf("post-floor result %d,%v", n, err)
	}
	key := nativeOrderID(j.state.SourceID, scope, d.Document)
	first := j.state.NativeOrders.Seen[key]
	if first.Reason != "captured" || first.RawSHA != lifecycleHash([]byte(first.Raw)) ||
		!strings.Contains(first.Raw, nativePatrisOrderCreated) || strings.Contains(first.Raw, "pdf") ||
		j.state.Stream.Tail != 0 || j.state.Stream.Acked != 0 {
		t.Fatal("wrong durable order custody or product cursor mutation")
	}
	restart()
	changed := d
	changed.Revision = "sha256:" + lifecycleHash([]byte("later corrected rows"))
	changed.HasCorrection, changed.FirstRecord, changed.LastRecord = true, 110, 115
	third := nativePatrisOrderSnapshot{scope, true, start.Add(2 * time.Second), 115, []nativePatrisOrderCandidate{changed}}
	if n, err := o.recordNativePatrisOrders(scope, third, false); n != 0 || err != nil || j.state.NativeOrders.Seen[key] != first {
		t.Fatalf("post-capture correction changed original bytes: %d,%v", n, err)
	}
	raw, recovery, err := o.nextCreationStreamFrameForConsumer(true)
	if raw != nil || recovery || err != nil {
		t.Fatalf("existing product stream offered an unqualified order: %v", err)
	}
}

func TestNativePatrisOrderCustodyRejectsAmbiguousScopeAndRegressedEvidence(t *testing.T) {
	s, _, cfg, base, start := creationStreamFixture(t)
	o := s.sourceDeliveryOutbox
	observeCreationStreamFixture(t, o, cfg, base, start)
	j := o.productCreations
	scope := nativeOrderFixtureScope()
	d := nativeOrderFixtureDoc("17", "41", "1", 10, 11, false)
	seed := nativePatrisOrderSnapshot{scope, true, start, 12, []nativePatrisOrderCandidate{d}}
	requireErr := func(approved nativePatrisOrderScope, got nativePatrisOrderSnapshot, baseline bool) {
		t.Helper()
		before, err := os.ReadFile(j.path)
		if err != nil {
			t.Fatal(err)
		}
		n, err := o.recordNativePatrisOrders(approved, got, baseline)
		after, readErr := os.ReadFile(j.path)
		if n != 0 || !errors.Is(err, errNativePatrisOrderCustody) || readErr != nil || !bytes.Equal(before, after) {
			t.Fatalf("bad or mutating reject: n=%d err=%v read=%v", n, err, readErr)
		}
	}
	requireErr(scope, seed, false)
	if n, err := o.recordNativePatrisOrders(scope, seed, true); n != 0 || err != nil {
		t.Fatalf("seed failed: %d,%v", n, err)
	}
	requireErr(scope, seed, true)
	requireErr(scope, seed, false)
	next := nativePatrisOrderSnapshot{scope, true, start.Add(time.Second), 30, nil}
	wrongScope := nativePatrisOrderScope{scope.BookSHA, "sha256:" + lifecycleHash([]byte("new epoch"))}
	bad := next
	bad.Scope = wrongScope
	requireErr(wrongScope, bad, false)
	bad = next
	bad.Complete = false
	requireErr(scope, bad, false)
	bad = next
	bad.HighRecord = 8
	requireErr(scope, bad, false)
	ambiguous := nativeOrderFixtureDoc("18", "42", "1", 20, 25, false)
	bad = next
	bad.Candidates = []nativePatrisOrderCandidate{ambiguous, ambiguous}
	requireErr(scope, bad, false)
	conflicting := d
	conflicting.Document.Factor = "43"
	bad = next
	bad.Candidates = []nativePatrisOrderCandidate{conflicting}
	requireErr(scope, bad, false)
	unknownType := ambiguous
	unknownType.NativeType = "14"
	bad = next
	bad.Candidates = []nativePatrisOrderCandidate{unknownType}
	requireErr(scope, bad, false)
	bad = next
	bad.Candidates = []nativePatrisOrderCandidate{ambiguous}
	oldPath := j.path
	j.path = t.TempDir()
	if n, err := o.recordNativePatrisOrders(scope, bad, false); n != 0 || err == nil || !j.state.NativeOrders.LastAt.Equal(start) || len(j.state.NativeOrders.Seen) != 1 {
		t.Fatalf("failed persistence escaped into order state: %d,%v", n, err)
	}
	j.path = oldPath
	if n, err := o.recordNativePatrisOrders(scope, bad, false); n != 1 || err != nil {
		t.Fatalf("quiet retry after known failed commit: %d,%v", n, err)
	}
	key := nativeOrderID(j.state.SourceID, scope, ambiguous.Document)
	entry := j.state.NativeOrders.Seen[key]
	entry.RawSHA = strings.Repeat("0", 64)
	j.state.NativeOrders.Seen[key] = entry
	if validSourceProductCreations(j.state) {
		t.Fatal("altered exact capture hash passed journal validation")
	}
}
