package server

import (
	"context"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recorddiff"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
	"testing"
	"time"
)

func TestExactAdditiveTarget(t *testing.T) {
	at := time.Now().UTC()
	rows := []canonical.Product{{ProductCode: "999000001", Name: "fixture a", Warnings: []string{}}, {ProductCode: "999000002", Name: "fixture b", Warnings: []string{}}}
	snapshot := func(products []canonical.Product, ts time.Time) *canonical.Envelope {
		return ackSnapshotAt(t, products, "fixture", ts)
	}
	prior := snapshot(rows[:1], at)
	target := snapshot(rows, at.Add(time.Second))
	delta := canonical.ChangeEnvelope(target, &recorddiff.ChangeSet{KeyField: "product_code", Added: []map[string]any{{"product_code": "999000002"}}})
	if !exactAdditiveTarget(prior, target, delta) {
		_, err := canonical.ApplyAdditiveUpdate(prior, delta)
		t.Fatalf("one new SKU: parent=%v target=%v additive=%v", canonical.ValidateEnvelopeIdentity(prior), canonical.ValidateEnvelopeIdentity(target), err)
	}
	altered := append([]canonical.Product(nil), rows...)
	altered[0].Name = "unrelated edit"
	if exactAdditiveTarget(prior, snapshot(altered, at.Add(time.Second)), delta) {
		t.Fatal("unrelated edit omitted")
	}
	if exactAdditiveTarget(target, target, delta) {
		t.Fatal("existing SKU accepted as new")
	}
}

func TestSingleWooStockOnly(t *testing.T) {
	at := time.Now().UTC()
	qty, nextQty := float64(1), float64(2)
	old := canonical.Product{ProductCode: "999000001", Name: "fixture", TotalStock: &qty}
	next := old
	next.TotalStock = &nextQty
	snapshot := func(p canonical.Product, ts time.Time) *canonical.Envelope {
		cfg := canonical.DefaultConfig()
		cfg.SourceID = "fixture"
		_, e, err := canonical.TransformContext(context.Background(), []map[string]any{{"Code": p.ProductCode, "name": p.Name, "ALLANBAR": *p.TotalStock}}, "kala.db", cfg, nil, ts)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	pre := snapshot(old, at)
	check := func(row canonical.Product, eventType string) bool {
		target := snapshot(row, at.Add(time.Second))
		delta := canonical.ChangeEnvelope(target, &recorddiff.ChangeSet{KeyField: "product_code", Added: []map[string]any{{"product_code": old.ProductCode}}})
		return singleWooCostStockDelta(updateout.Config{Mode: "changes"}, updateout.Event{Type: eventType, Contract: delta, SnapshotContract: target}, pre)
	}
	if !check(next, "update") {
		t.Fatal("actual stock update rejected")
	}
	if check(next, "initial") {
		t.Fatal("initial accepted")
	}
	if check(old, "update") {
		t.Fatal("no-op accepted")
	}
	next.Name = "also edited identity"
	if check(next, "update") {
		t.Fatal("mixed editorial accepted")
	}
}
