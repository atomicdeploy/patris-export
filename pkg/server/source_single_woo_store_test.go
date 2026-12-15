package server

import (
	"context"
	"encoding/json"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/recorddiff"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestNativeImmediateFileRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "outbox.json")
	original := []byte("existing protected legacy state")
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	makeStore := func() nativeImmediateStore {
		return nativeImmediateStore{outbox: &sourceDeliveryOutbox{path: path}, destination: "fixture", source: "fixture", dataset: "fixture.db"}
	}
	s := makeStore()
	j, e := s.readLocked()
	if e != nil {
		t.Fatal(e)
	}
	j.Operation = &immediateOperation{Body: []byte("synthetic")}
	j.Pending = map[string]immediateIntent{"B": {Stock: new(string)}}
	if e = s.writeLocked(j); e != nil {
		t.Fatal(e)
	}
	peer := &immediateFixturePeer{lose: true}
	if deliverImmediateOnce(context.Background(), s, peer) == nil {
		t.Fatal("lost response accepted")
	}
	restart := makeStore()
	op, e := restart.load()
	if e != nil || !op.Attempted {
		t.Fatal("attempt lost on reopen")
	}
	peer.lose = false
	if e = deliverImmediateOnce(context.Background(), restart, peer); e != nil || !reflect.DeepEqual(peer.phases, []bool{false, true}) {
		t.Fatal("restart did not use only status", e)
	}
	loaded, e := restart.readLocked()
	if e != nil || loaded.Pending["B"].Stock == nil || loaded.Operation.ReceiptEffect == "" {
		t.Fatal("state not persisted")
	}
	got, _ := os.ReadFile(path)
	if !reflect.DeepEqual(got, original) {
		t.Fatal("legacy file changed")
	}
	restart.outbox.state.Active = &sourceDeliveryOutboxEntry{Attempts: 1, OutcomeUnknown: true}
	if _, e = restart.load(); e == nil {
		t.Fatal("historical ambiguity bypassed")
	}
}

func TestNativePendingRevertRetainsOtherSKUAndClearsExactNoop(t *testing.T) {
	p := filepath.Join(t.TempDir(), "native")
	s := nativeImmediateStore{outbox: &sourceDeliveryOutbox{path: p}, destination: "fixture", source: "fixture", dataset: "kala.db"}
	at := time.Now().UTC()
	v := float64(1)
	rows := []canonical.Product{{ProductCode: "999000001", TotalStock: &v}, {ProductCode: "999000002", TotalStock: &v}}
	pre := ackSnapshotAt(t, rows, "fixture", at)
	cfg := updateout.Config{Mode: "changes"}
	targets := func(qty int) updateout.Event {
		x := canonical.DefaultConfig()
		x.SourceID = "fixture"
		_, full, err := canonical.TransformContext(context.Background(), []map[string]any{
			{"Code": rows[0].ProductCode, "name": "", "ALLANBAR": qty}, {"Code": rows[1].ProductCode, "name": "", "ALLANBAR": 1}}, "kala.db", x, nil, at.Add(time.Second))
		if err != nil {
			t.Fatal(err)
		}
		d := canonical.ChangeEnvelope(full, &recorddiff.ChangeSet{KeyField: "product_code", Added: []map[string]any{{"product_code": rows[0].ProductCode}}})
		return updateout.Event{Type: "update", Contract: d, SnapshotContract: full}
	}
	first := targets(2)
	if !singleWooCostStockDelta(cfg, first, pre) {
		t.Fatal("stock change not captured")
	}
	if e := s.retainSingleWooDeltaLocked(pre, first.Contract); e != nil {
		t.Fatal(e)
	}
	// Preserve an independently retained SKU throughout this exact revert.
	j, e := s.readLocked()
	if e != nil {
		t.Fatal(e)
	}
	j.Pending[rows[1].ProductCode] = immediateIntent{Stock: new(string)}
	if e = s.writeLocked(j); e != nil {
		t.Fatal(e)
	}
	final := targets(1)
	if singleWooCostStockDelta(cfg, final, pre) || !singleWooCostStockDelta(cfg, final, pre, j.Pending) {
		t.Fatal("exact revert gate failed")
	}
	if e = s.retainSingleWooDeltaLocked(pre, final.Contract); e != nil {
		t.Fatal(e)
	}
	j, e = s.readLocked()
	if e != nil || len(j.Pending) != 1 || j.Pending[rows[1].ProductCode].Stock == nil {
		t.Fatal("revert discarded unrelated SKU or retained no-op")
	}
}

func TestNativeImmediateMintPersistsExactParentAndNoopExcluded(t *testing.T) {
	p := filepath.Join(t.TempDir(), "native")
	s := nativeImmediateStore{outbox: &sourceDeliveryOutbox{path: p}, destination: "fixture", source: "fixture", dataset: "kala.db"}
	at := time.Now().UTC()
	rows := []canonical.Product{{ProductCode: "999000001"}, {ProductCode: "999000002"}}
	cfg := canonical.DefaultConfig()
	cfg.SourceID = "fixture"
	cfg.Pricing.Mode = pricingcatalog.ModeDigitalogic
	cfg.Pricing.Digitalogic.BaseURL = "https://fixture.invalid"
	_, parent, err := canonical.TransformContext(context.Background(), []map[string]any{
		{"Code": rows[0].ProductCode, "ALLANBAR": 1}, {"Code": rows[1].ProductCode, "ALLANBAR": 1},
	}, "kala.db", cfg, immediateFixtureOwner{}, at)
	if err != nil {
		t.Fatal(err)
	}

	j, e := s.readLocked()
	if e != nil {
		t.Fatal(e)
	}
	stock := "[2,{}]"
	j.Pending = map[string]immediateIntent{"999000001": {Stock: &stock}}
	if e = s.writeLocked(j); e != nil {
		t.Fatal(e)
	}
	op, e := s.mintImmediateLocked(parent, at.Add(time.Second))
	if e != nil {
		t.Fatal(e)
	}
	var body struct {
		Parent   string              `json:"base_revision"`
		Type     string              `json:"event_type"`
		Products []canonical.Product `json:"products"`
	}
	if json.Unmarshal(op.Body, &body) != nil || body.Parent != parent.Source.Revision ||
		body.Type != "update" || len(body.Products) != 1 || body.Products[0].ProductCode != rows[0].ProductCode ||
		op.Selector.Source.Revision == parent.Source.Revision {
		t.Fatal("not an exact one-row delta")
	}
	if _, e = s.mintImmediateLocked(parent, at.Add(2*time.Second)); e == nil {
		t.Fatal("immutable op reminted")
	}
	saved, e := s.load()
	if e != nil || !reflect.DeepEqual(saved.Selector, op.Selector) || !reflect.DeepEqual(saved.Body, op.Body) {
		t.Fatal("op not durably sealed", e)
	}
	peer := &immediateFixturePeer{}
	if e = deliverImmediateOnce(context.Background(), s, peer); e != nil {
		t.Fatal(e)
	}
	j, e = s.readLocked()
	if e != nil {
		t.Fatal(e)
	}
	newest := "[3,{}]"
	other := "[4,{}]"
	j.Pending = mergeImmediateIntent(j.Pending, rows[0].ProductCode, immediateIntent{Stock: &newest}, immediateFacts{}, true)
	j.Pending = mergeImmediateIntent(j.Pending, rows[1].ProductCode, immediateIntent{Stock: &other}, immediateFacts{}, true)
	if e = s.writeLocked(j); e != nil {
		t.Fatal(e)
	}
	// Reopen the durable journal before rebase; no active-memory witness.
	s.outbox = &sourceDeliveryOutbox{path: p}
	j, e = s.readLocked()
	if e != nil {
		t.Fatal(e)
	}
	if e = s.rebaseImmediateLocked(j); e != nil {
		t.Fatal(e)
	}
	j, e = s.readLocked()
	if e != nil || j.Operation != nil || j.Base.Source.Revision != op.Selector.Source.Revision ||
		*j.Pending[rows[0].ProductCode].Stock != newest || *j.Pending[rows[1].ProductCode].Stock != other {
		t.Fatal("durable rebase discarded new/unrelated intent")
	}
	second, e := s.mintImmediateLocked(j.Base, at.Add(2*time.Second))
	if e != nil || second.Selector.BaseRevision != op.Selector.Source.Revision || second.Selector.EventID == op.Selector.EventID {
		t.Fatal("second operation did not bind acknowledged first effect", e)
	}
	if e = deliverImmediateOnce(context.Background(), s, peer); e != nil {
		t.Fatal(e)
	}
	j, e = s.readLocked()
	if e != nil {
		t.Fatal(e)
	}
	if e = s.rebaseImmediateLocked(j); e != nil {
		t.Fatal(e)
	}
	j, e = s.readLocked()
	if e != nil || len(j.Pending) != 0 || j.Base.Source.Revision != second.Selector.Source.Revision {
		t.Fatal("terminal intents remained")
	}

}

type immediateFixtureOwner struct{}

func (immediateFixtureOwner) Owner(context.Context) pricingcatalog.Resolution {
	return pricingcatalog.Resolution{Authority: pricingcatalog.AuthorityPHP, CatalogStatus: "fresh"}
}
func (immediateFixtureOwner) Resolve(context.Context, string) pricingcatalog.Resolution {
	return pricingcatalog.Resolution{}
}
