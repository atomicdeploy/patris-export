package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"reflect"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const immediateJournalSchema = "patris.single-woo-intent.v1"
const immediateJournalMax = 4 << 20

type immediateJournal struct {
	Schema      string
	Destination string
	SourceID    string
	Dataset     string
	Pending     map[string]immediateIntent
	Operation   *immediateOperation
	Base        *canonical.Envelope
}

type nativeImmediateStore struct {
	outbox                       *sourceDeliveryOutbox
	destination, source, dataset string
}

func (s nativeImmediateStore) readLocked() (immediateJournal, error) {
	baseline := immediateJournal{Schema: immediateJournalSchema, Destination: s.destination, SourceID: s.source, Dataset: s.dataset}
	f, e := os.Open(s.outbox.path + ".single-woo-v1")
	if errors.Is(e, os.ErrNotExist) {
		return baseline, nil
	}
	if e != nil {
		return baseline, e
	}
	defer f.Close()
	data, e := io.ReadAll(io.LimitReader(f, immediateJournalMax+1))
	var v immediateJournal
	if e != nil || len(data) > immediateJournalMax || json.Unmarshal(data, &v) != nil ||
		v.Schema != baseline.Schema || v.Destination != baseline.Destination || v.SourceID != baseline.SourceID || v.Dataset != baseline.Dataset {
		return baseline, errSingleWooDeltaPeerUnavailable
	}
	return v, nil
}

func (s nativeImmediateStore) writeLocked(v immediateJournal) error {
	return persistSourceDeliveryState(s.outbox.path+".single-woo-v1", ".single-woo-*.tmp", v, immediateJournalMax, errSingleWooDeltaPeerUnavailable)
}

func (s nativeImmediateStore) load() (immediateOperation, error) {
	s.outbox.mu.Lock()
	defer s.outbox.mu.Unlock()
	if s.outbox.state.Active != nil || s.outbox.state.Latest != nil {
		return immediateOperation{}, errSingleWooDeltaPeerUnavailable
	}
	journal, e := s.readLocked()
	if e != nil {
		return immediateOperation{}, e
	}
	if journal.Operation == nil {
		return immediateOperation{}, errSingleWooDeltaPeerUnavailable
	}
	return *journal.Operation, nil
}

func (s nativeImmediateStore) compareAndSwap(old, next immediateOperation) error {
	s.outbox.mu.Lock()
	defer s.outbox.mu.Unlock()
	if s.outbox.state.Active != nil || s.outbox.state.Latest != nil {
		return errSingleWooDeltaPeerUnavailable
	}
	journal, e := s.readLocked()
	if e != nil {
		return e
	}
	if journal.Operation == nil || !reflect.DeepEqual(*journal.Operation, old) ||
		!reflect.DeepEqual(old.Body, next.Body) || !reflect.DeepEqual(old.Selector, next.Selector) || !reflect.DeepEqual(old.Target, next.Target) || !reflect.DeepEqual(old.Claimed, next.Claimed) ||
		(old.Attempted && !next.Attempted) || old.ReceiptEffect != "" || (next.ReceiptEffect != "" && (!old.Attempted || !validDiscoveryDigest(next.ReceiptEffect))) {
		return errSingleWooDeltaPeerUnavailable
	}
	journal.Operation = &next
	return s.writeLocked(journal)
}

// retainSingleWooDeltaLocked persists only pending intents. It intentionally
// does not alter the legacy queue, its revision, or any in-flight offer.
func (s nativeImmediateStore) retainSingleWooDeltaLocked(base, observed *canonical.Envelope) error {
	j, e := s.readLocked()
	if e != nil {
		return e
	}
	prior := make(map[string]canonical.Product, len(base.Products))
	for _, row := range base.Products {
		prior[row.ProductCode] = row
	}
	encoded := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	// Every vetted observed row carries absolute stock and cost inputs. Preserve
	// related values together so a later exact receipt can rebase them.
	stock := func(p canonical.Product) string { return encoded([]any{p.TotalStock, p.WarehouseStock}) }
	cost := func(p canonical.Product) string { return encoded([]any{p.ForeignPrice, p.PurchasePriceSource}) }
	for _, row := range observed.Products {
		old, ok := prior[row.ProductCode]
		if !ok {
			return errSingleWooDeltaPeerUnavailable
		}
		a, b := stock(row), cost(row)
		j.Pending = mergeImmediateIntent(j.Pending, row.ProductCode, immediateIntent{Stock: &a, PurchaseCost: &b},
			immediateFacts{Stock: stock(old), PurchaseCost: cost(old)}, j.Operation != nil)
	}
	return s.writeLocked(j)
}

// mintImmediateLocked reconstructs the exact target revision, seals immutable
// update bytes, and saves them before any worker can reserve a transmission.
// The caller must separately authenticate the matched immediate receiver.
func (s nativeImmediateStore) rebaseImmediateLocked(j immediateJournal) error {
	op := j.Operation
	if op == nil || !op.Attempted || !validDiscoveryDigest(op.ReceiptEffect) ||
		canonical.ValidateEnvelopeIdentity(op.Target) != nil || !op.Target.Source.SameIdentity(op.Selector.Source) ||
		op.Target.GeneratedAt != op.Selector.GeneratedAt {
		return errSingleWooDeltaPeerUnavailable
	}
	for sku, claimed := range op.Claimed {
		pending, exists := j.Pending[sku]
		if !exists {
			continue
		}
		if claimed.Stock != nil && pending.Stock != nil && pending.StockGeneration == claimed.StockGeneration && *pending.Stock == *claimed.Stock {
			pending.Stock = nil
		}
		if claimed.PurchaseCost != nil && pending.PurchaseCost != nil && pending.CostGeneration == claimed.CostGeneration && *pending.PurchaseCost == *claimed.PurchaseCost {
			pending.PurchaseCost = nil
		}
		if pending.Stock == nil && pending.PurchaseCost == nil {
			delete(j.Pending, sku)
		} else {
			j.Pending[sku] = pending
		}
	}
	j.Base = op.Target
	j.Operation = nil
	return s.writeLocked(j)
}

func (s nativeImmediateStore) mintImmediateLocked(parent *canonical.Envelope, observed time.Time) (immediateOperation, error) {
	var op immediateOperation
	if s.outbox.state.Active != nil || s.outbox.state.Latest != nil || parent == nil ||
		parent.Source.ID != s.source || parent.Source.Dataset != s.dataset {
		return op, errSingleWooDeltaPeerUnavailable
	}
	state, e := s.readLocked()
	if e != nil || state.Operation != nil {
		return op, errSingleWooDeltaPeerUnavailable
	}
	typed := make(map[string]canonical.ImmediateFacts, len(state.Pending))
	for sku, v := range state.Pending {
		var f canonical.ImmediateFacts
		if v.Stock != nil && json.Unmarshal([]byte(*v.Stock), &f.Stock) != nil {
			return op, errSingleWooDeltaPeerUnavailable
		}
		if v.PurchaseCost != nil && json.Unmarshal([]byte(*v.PurchaseCost), &f.Cost) != nil {
			return op, errSingleWooDeltaPeerUnavailable
		}
		typed[sku] = f
	}
	delta, target, e := canonical.ProjectImmediateUpdateAndTarget(parent, typed, observed)
	if e != nil {
		return op, e
	}
	body, e := json.Marshal(delta)
	if e != nil {
		return op, e
	}
	op = immediateOperation{Selector: immediateSelector{
		EventID: delta.EventID, Source: delta.Source, GeneratedAt: delta.GeneratedAt,
		BaseRevision: parent.Source.Revision, BodySHA: fmt.Sprintf("sha256:%x", sha256.Sum256(body)),
	}, Body: body, Target: target, Claimed: state.Pending}
	state.Operation = &op
	if e = s.writeLocked(state); e != nil {
		return immediateOperation{}, e
	}
	return op, nil
}

// processSingleWooOnce is called by the existing sender scheduler. An actual
// peer enrollment must authorize this exact receiver and parent before minting.
func (o *sourceDeliveryOutbox) processSingleWooOnce(ctx context.Context) (bool, time.Duration) {
	cfg := o.server.Config()
	if !cfg.SendUpdates.SingleWooDelta || o.immediatePeer == nil {
		return false, 0
	}
	o.mu.Lock()
	if o.state.Active != nil || o.state.Latest != nil || o.productCreations == nil || o.productCreations.state.NativeHead == nil {
		o.mu.Unlock()
		return false, 0
	}
	parent, ok := o.productCreations.state.NativeHead.snapshot()
	if !ok {
		o.mu.Unlock()
		return false, 0
	}
	store := nativeImmediateStore{outbox: o, destination: sourceDeliveryDestinationKey(cfg), source: parent.Source.ID, dataset: parent.Source.Dataset}
	journal, e := store.readLocked()
	if e == nil && journal.Operation != nil && journal.Operation.ReceiptEffect != "" {
		e = store.rebaseImmediateLocked(journal)
		if e == nil {
			journal, e = store.readLocked()
		}
	}
	if e == nil && journal.Base != nil && canonical.ValidateEnvelopeIdentity(journal.Base) == nil {
		parent = journal.Base
	}
	o.mu.Unlock()
	if e != nil || journal.Operation == nil && len(journal.Pending) == 0 {
		return false, 0
	}
	peer, e := o.immediatePeer(ctx, cfg, parent)
	if e != nil || peer == nil {
		return true, sourceDeliveryRetryMaximum
	}
	if journal.Operation == nil {
		o.mu.Lock()
		live, valid := o.productCreations.state.NativeHead.snapshot()
		current, readErr := store.readLocked()
		if readErr == nil && current.Base != nil {
			live = current.Base
			valid = canonical.ValidateEnvelopeIdentity(live) == nil
		}
		if readErr != nil || !valid || !live.Source.SameIdentity(parent.Source) || live.EventID != parent.EventID {
			o.mu.Unlock()
			return true, sourceDeliveryRetryMaximum
		}
		_, e = store.mintImmediateLocked(parent, o.now())
		o.mu.Unlock()
		if e != nil {
			return true, sourceDeliveryRetryMaximum
		}
	}
	if e = deliverImmediateOnce(ctx, store, peer); e != nil {
		return true, sourceDeliveryRetryMaximum
	}
	return true, 0
}
