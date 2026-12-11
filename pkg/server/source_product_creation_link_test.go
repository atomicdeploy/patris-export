package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

func TestCreationLinkWorkerPreservesFirstCaptureAcrossCoalescingAndRestart(t *testing.T) {
	var calls []sourceLifecycleOperation
	var items [][]byte
	binding := &sourceLifecycleBinding{scope: "fixture-wp", creationLink: func(_ context.Context, op sourceLifecycleOperation, raw []byte, item sourceCreationLinkItem) (sourceLifecycleReply, error) {
		calls = append(calls, op)
		encoded, err := json.Marshal(item)
		if err != nil {
			return sourceLifecycleReply{}, err
		}
		items = append(items, encoded)
		// A transport cannot mutate its caller's original bytes by retaining
		// and editing the typed item supplied to it.
		item.Event.EventBytes[0] = 0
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
	var item sourceCreationLinkItem
	if json.Unmarshal(items[0], &item) != nil || item.Event.Schema != lifecycleAdmissionSchema || item.Event.EventSHA256 != lifecycleHash(item.Event.EventBytes) ||
		item.ProductCode != lifecycleFixtureCode || item.RecordHash != firstHash || item.Capture.SnapshotID != oldSnapshot.EventID {
		t.Fatal("worker did not pass the typed creation-link item with original event bytes")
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
	newBinding := &sourceLifecycleBinding{scope: old.scope, creationLink: func(context.Context, sourceLifecycleOperation, []byte, sourceCreationLinkItem) (sourceLifecycleReply, error) {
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
