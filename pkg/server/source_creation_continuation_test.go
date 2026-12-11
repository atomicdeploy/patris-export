package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recordpipe"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

func TestCreationContinuationReservesOneObservationBeforeWire(t *testing.T) {
	for _, count := range []int{9, 17} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			s, path, cfg, baseline, start := protectedRuntimeFixture(t, "https://owner.invalid")
			cfg.SendUpdates.Mode = "full" // partials must not inherit full substitution
			if err := s.config.Replace(cfg); err != nil {
				t.Fatal(err)
			}
			o, err := newSourceDeliveryOutbox(s, path)
			if err != nil {
				t.Fatal(err)
			}
			observe := func(snapshot *canonical.Envelope, at time.Time) {
				t.Helper()
				if err := o.enqueueWithObservation(cfg, sourceSnapshotEvent(recordpipe.Result{Contract: snapshot}, "kala.db", at), at, at, true); err != nil {
					t.Fatal(err)
				}
			}
			observe(baseline, start)
			rows := []canonical.Product{{ProductCode: "100001987", Name: "unrelated existing row changed"}}
			for i := count; i > 0; i-- {
				rows = append(rows, canonical.Product{ProductCode: fmt.Sprintf("%09d", 9000+i), Name: "Fixture part"})
			}
			at := start.Add(time.Second)
			original := ackSnapshotAt(t, rows, cfg.Canonical.SourceID, at)
			observe(original, at)
			committedPrior := sourceDeliveryReceiptProbe{Schema: sourceDeliveryReceiptSchema, Status: sourceDeliveryReceiptApplied, Source: baseline.Source,
				EventID: baseline.EventID, GeneratedAt: baseline.GeneratedAt, ObservedAt: at.Format(time.RFC3339Nano)}
			first, _ := json.Marshal(o.productCreations.state)
			o.mu.Lock()
			forged := committedPrior
			forged.PendingProducts = 1
			_, invalid := o.reserveCreationContinuationLocked(cfg, baseline, forged)
			if invalid == nil || o.state.Active.CreationContinuation != nil {
				o.mu.Unlock()
				t.Fatal("an unsettled prior receipt obtained a plan")
			}
			plan, err := o.reserveCreationContinuationLocked(cfg, baseline, committedPrior)
			o.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			retained, _ := json.Marshal(plan)
			if len(plan.Parts) != (count+7)/8 || !plan.valid(original) || plan.Final.EventID == original.EventID || plan.Final.Source.Revision != original.Source.Revision {
				t.Fatal("expected ordered bound partials plus a distinct complete input with unchanged final revision")
			}
			o, err = newSourceDeliveryOutbox(s, path)
			if err != nil {
				t.Fatal(err)
			}
			after, _ := json.Marshal(o.productCreations.state)
			loaded, _ := json.Marshal(o.state.Active.CreationContinuation)
			if string(first) != string(after) || string(retained) != string(loaded) || o.state.Active.Attempts != 0 || !o.state.Active.ProtectedCreationLink ||
				o.productCreations.captured != count || sourceDeliveryEntryID(o.state.Active) != original.EventID {
				t.Fatal("local plan changed first captures or lost ordered input across restart")
			}
			verifyContinuationInputs(t, o, plan, baseline, original, at)
			if pending, _ := o.processOnce(); !pending || o.state.Active.Attempts != 0 {
				t.Fatal("source milestone must not fall through to ordinary transport")
			}
		})
	}
}

func verifyContinuationInputs(t *testing.T, o *sourceDeliveryOutbox, plan *sourceCreationContinuation, baseline, original *canonical.Envelope, at time.Time) {
	t.Helper()
	simulated := map[string]canonical.Product{baseline.Products[0].ProductCode: baseline.Products[0]}
	delivery := o.server.Config().SendUpdates
	delivery.Mode = "changes"
	for i, part := range plan.Parts {
		if part.Input.GeneratedAt != at.Add(time.Duration(i)*time.Nanosecond).Format(time.RFC3339Nano) || part.Input.Source.Revision == original.Source.Revision {
			t.Fatal("partial borrowed an unrelated final revision or moved before its genuine capture")
		}
		for i, row := range part.Input.Products {
			simulated[row.ProductCode] = row
			first := o.productCreations.state.Seen[row.ProductCode]
			if first.Witness.GeneratedAt != original.GeneratedAt || first.SnapshotEventID != original.EventID || first.SourceRevision != original.Source.Revision ||
				part.OriginalEvents[i].ID != first.EventID || part.OriginalEvents[i].SHA256 != first.Delivery.EventSHA256 {
				t.Fatal("partial substituted an artificial capture time, ID or hash")
			}
		}
		merged := canonical.NewCatalogEnvelope(slices.Collect(maps.Values(simulated)), part.Input.Categories, part.Input.ExcludedCodes,
			part.Input.Source.Dataset, part.Input.Source.ID, at, part.Input.QuarantinedCodes...)
		if part.Input.Source.Revision != merged.Source.Revision {
			t.Fatal("partial revision did not describe cumulative raw receiver state")
		}
		wire, err := prepareCreationLinkCatalog(delivery, updateout.Event{Type: "update", Contract: part.Input}, o.productCreations.state)
		if err != nil || wire.Selector.CatalogInputBodySHA256 != part.LinkedBodySHA256 || wire.Required != len(part.Input.Products) || wire.Framed != wire.Required {
			t.Fatalf("restart changed exact future carrier under explicit delta: %v", err)
		}
	}
	lastTime, _ := time.Parse(time.RFC3339Nano, plan.Final.GeneratedAt)
	final, err := canonical.RetimeSnapshot(original, lastTime)
	if err != nil || final.EventID != plan.Final.EventID || final.Source.Revision != original.Source.Revision || len(final.Products) != len(simulated) ||
		simulated[baseline.Products[0].ProductCode].RecordHash != baseline.Products[0].RecordHash || final.Products[len(final.Products)-1].Name != "unrelated existing row changed" {
		t.Fatalf("complete input failed to preserve original catalog convergence: %v", err)
	}
}
