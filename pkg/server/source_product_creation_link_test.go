package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

func TestCreationLinkWorkerPreservesFirstCaptureAcrossCoalescingAndRestart(t *testing.T) {
	var calls []sourceLifecycleOperation
	var items [][]byte
	binding := &sourceLifecycleBinding{scope: "fixture-wp", creationLink: func(_ context.Context, op sourceLifecycleOperation, raw []byte, linked sourceCreationLinkAdmission) (sourceLifecycleReply, error) {
		calls = append(calls, op)
		encoded, err := json.Marshal(linked)
		if err != nil {
			return sourceLifecycleReply{}, err
		}
		items = append(items, encoded)
		// A transport cannot mutate its caller's original bytes by retaining
		// and editing the typed item supplied to it.
		linked.Item.Event.EventBytes[0] = 0
		if op == lifecycleAdmit {
			return sourceLifecycleReply{}, errors.New("fixture acknowledgement lost")
		}
		return fixtureLifecycleReceipt(t, op, raw, "not_required"), nil
	}}
	o, now := lifecycleFixture(t, binding)
	journal := o.productCreations
	retained := journal.state.Seen[lifecycleFixtureCode]
	if journal.state.Schema != sourceProductCreationLinkSchema || !retained.Witness.valid() {
		t.Fatal("explicit creation-link worker did not retain the first witness")
	}
	oldSnapshot := o.state.Latest.Event.SnapshotContract
	if retained.Witness.GeneratedAt != oldSnapshot.GeneratedAt || retained.SnapshotEventID != oldSnapshot.EventID || retained.SourceRevision != oldSnapshot.Source.Revision {
		t.Fatal("witness did not retain the exact first snapshot tuple")
	}
	productHash := func(e *canonical.Envelope) string {
		for _, row := range e.Products {
			if row.ProductCode == lifecycleFixtureCode {
				return row.RecordHash
			}
		}
		t.Fatal("exact product is absent")
		return ""
	}
	firstHash := productHash(oldSnapshot)
	if retained.Witness.RecordHash != firstHash {
		t.Fatal("first record hash was not retained")
	}
	runLifecycleOnce(t, o, false)
	if _, pending := o.productLifecycleNextCheck(); pending || len(calls) != 0 {
		t.Fatal("unanchored V4 capture continued or polled the issuer")
	}
	prepared := fixtureReserveCreationLink(t, o)
	select {
	case <-o.lifecycleWake:
	default:
		t.Fatal("persisting the active anchor did not wake the issuer")
	}
	for i, products := range [][]canonical.Product{
		{{ProductCode: "100001987", Name: "unrelated edit"}, {ProductCode: lifecycleFixtureCode}},
		{{ProductCode: "100001987", Name: "unrelated edit"}, {ProductCode: lifecycleFixtureCode, Name: "edited later"}},
	} {
		*now = now.Add(time.Second)
		latest := ackSnapshotAt(t, products, journal.state.SourceID, *now)
		if latest.Source.Revision == retained.SourceRevision || (productHash(latest) == firstHash) != (i == 0) {
			t.Fatal("fixture did not separate the capture and delivered catalog revision/row domains")
		}
		cfg := o.server.Config()
		if err := o.captureUnchangedProductObservation(cfg, latest, *now, *now); err != nil {
			t.Fatal(err)
		}
	}
	runLifecycleOnce(t, o, true)
	plain := &sourceLifecycleBinding{scope: binding.scope, exchange: func(context.Context, sourceLifecycleOperation, []byte) (sourceLifecycleReply, error) {
		return sourceLifecycleReply{}, errors.New("plain adapter must not open the witness journal")
	}}
	if _, err := newSourceDeliveryOutboxWithLifecycle(o.server, o.path, plain); !errors.Is(err, errSourceProductLifecycleScope) {
		t.Fatalf("plain v3 binding accepted a witness journal: %v", err)
	}
	*now = now.Add(time.Minute)
	reopened, err := newSourceDeliveryOutboxWithLifecycle(o.server, o.path, binding)
	if err != nil {
		t.Fatal(err)
	}
	reopened.now = func() time.Time { return *now }
	runLifecycleOnce(t, reopened, true)
	final := reopened.productCreations.state.Seen[lifecycleFixtureCode]
	if len(calls) != 2 || calls[0] != lifecycleAdmit || calls[1] != lifecycleStatus || !bytes.Equal(items[0], items[1]) ||
		final.Witness.RecordHash != firstHash || final.Witness.GeneratedAt != oldSnapshot.GeneratedAt || !bytes.Equal(final.Delivery.EventBytes, retained.Delivery.EventBytes) ||
		final.Delivery.State != "committed" {
		t.Fatal("restart did not status-check the exact original event and capture witness")
	}
	var linked sourceCreationLinkAdmission
	if json.Unmarshal(items[0], &linked) != nil || linked.Item.Event.Schema != lifecycleAdmissionSchema || linked.Item.Event.EventSHA256 != lifecycleHash(linked.Item.Event.EventBytes) ||
		linked.Item.ProductCode != lifecycleFixtureCode || linked.Item.RecordHash != firstHash || linked.Item.Capture.SnapshotID != oldSnapshot.EventID ||
		linked.Witness.CatalogInputBodySHA256 != prepared.Selector.CatalogInputBodySHA256 || linked.Witness.CatalogEventID != prepared.Selector.EventID ||
		linked.Witness.CaptureSnapshotID != linked.Item.Capture.SnapshotID || linked.Witness.EventSHA256 != linked.Item.Event.EventSHA256 {
		t.Fatal("worker did not pass the typed creation-link item with the original anchored capture and bytes")
	}
}

func fixtureReserveCreationLink(t *testing.T, o *sourceDeliveryOutbox) preparedCreationLinkCatalog {
	t.Helper()
	// Consume the first watcher wake so a later wake proves anchor persistence.
	select {
	case <-o.lifecycleWake:
	default:
	}
	o.mu.Lock()
	baseline := *o.state.Active
	_, err := o.completeActiveLocked(baseline, sourceDeliveryEntryContract(&baseline).Source)
	o.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := o.reserveCreationLinkCatalog()
	if err != nil {
		t.Fatal(err)
	}
	return prepared
}

func TestCreationLinkWorkerNeverReissuesAndIgnoresRetargetedDestination(t *testing.T) {
	var calls []sourceLifecycleOperation
	binding := &sourceLifecycleBinding{scope: "fixture-wp", creationLink: func(_ context.Context, op sourceLifecycleOperation, _ []byte, linked sourceCreationLinkAdmission) (sourceLifecycleReply, error) {
		calls = append(calls, op)
		if op == lifecycleAdmit {
			return sourceLifecycleReply{}, errors.New("fixture unknown write outcome")
		}
		return sourceLifecycleReply{Status: http.StatusNotFound, VerifiedAbsent: &sourceLifecycleAbsence{
			Scope: "fixture-wp", EventID: linked.Witness.EventID, EventSHA256: linked.Witness.EventSHA256,
		}}, nil
	}}
	o, at := lifecycleFixture(t, binding)
	fixtureReserveCreationLink(t, o)
	original := o.server.Config()
	retargeted := original
	retargeted.SendUpdates.URL = "https://different.example.invalid/product-sync"
	if err := o.server.config.Replace(retargeted); err != nil {
		t.Fatal(err)
	}
	runLifecycleOnce(t, o, false)
	if _, ok := o.readCreationLinkWitness(binding.scope, "fixture-office", "kala.db", lifecycleFixtureCode, lifecycleFixtureID); ok || len(calls) != 0 {
		t.Fatal("a retained witness escaped to a different configured destination")
	}
	if err := o.server.config.Replace(original); err != nil {
		t.Fatal(err)
	}
	runLifecycleOnce(t, o, true)
	*at = at.Add(time.Minute)
	runLifecycleOnce(t, o, true)
	*at = at.Add(time.Minute)
	runLifecycleOnce(t, o, false)
	final := o.productCreations.state.Seen[lifecycleFixtureCode]
	if len(calls) != 2 || calls[0] != lifecycleAdmit || calls[1] != lifecycleStatus || final.Delivery.State != "held" || final.Delivery.Admissions != 1 {
		t.Fatal("even a typed absence must not authorize a V4 second write")
	}
}

func TestCreationLinkWorkerHoldsLegacyUnwitnessedJournalWithoutRewrite(t *testing.T) {
	old := &sourceLifecycleBinding{scope: "fixture-wp", exchange: func(context.Context, sourceLifecycleOperation, []byte) (sourceLifecycleReply, error) {
		return sourceLifecycleReply{}, nil
	}}
	o, _ := lifecycleFixture(t, old)
	path := o.productCreations.path
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	newBinding := &sourceLifecycleBinding{scope: old.scope, creationLink: func(context.Context, sourceLifecycleOperation, []byte, sourceCreationLinkAdmission) (sourceLifecycleReply, error) {
		return sourceLifecycleReply{}, errors.New("old entries have no capture witness")
	}}
	if _, err := newSourceDeliveryOutboxWithLifecycle(o.server, o.path, newBinding); !errors.Is(err, errSourceProductLifecycleScope) {
		t.Fatalf("v3 state was not held: %v", err)
	}
	after, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(before, after) {
		t.Fatal("attempted qualification changed the prior journal")
	}
}

func TestCreationLinkWorkerDoesNotBackfillOlderV4FirstFacts(t *testing.T) {
	o, at := fixtureCreationLinkCatalog(t)
	fixtureReserveCreationLink(t, o)
	j := o.productCreations
	// Make a fixture for an older, readable V4 record with no first facts.
	previous := *j.state.Seen[lifecycleFixtureCode]
	witness := *previous.Witness
	witness.PublicFactsJSON = ""
	previous.Witness = &witness
	if err := j.replaceLifecycleRecord(lifecycleFixtureCode, &previous); err != nil {
		t.Fatal(err)
	}
	*at = at.Add(time.Second)
	latest := ackSnapshotAt(t, []canonical.Product{{ProductCode: lifecycleFixtureCode, Name: "later title"}}, j.state.SourceID, *at)
	if err := o.captureUnchangedProductObservation(o.server.Config(), latest, *at, *at); err != nil {
		t.Fatal(err)
	}
	if _, pending := o.productLifecycleNextCheck(); pending || j.state.Seen[lifecycleFixtureCode].Witness.PublicFactsJSON != "" {
		t.Fatal("an older first capture was rewritten or scheduled from a later row")
	}
	if _, ok := o.readCreationLinkWitness(j.state.LifecycleScope, j.state.SourceID, j.state.Dataset, lifecycleFixtureCode, lifecycleFixtureID); ok {
		t.Fatal("issuer read admitted a source whose original facts were never retained")
	}
	runLifecycleOnce(t, o, false)
}
