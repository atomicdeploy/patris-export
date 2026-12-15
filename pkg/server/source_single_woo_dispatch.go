package server

import (
	"context"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

type immediateOperation struct {
	Selector      immediateSelector
	Body          []byte
	Attempted     bool
	ReceiptEffect string
	Target        *canonical.Envelope
	Claimed       map[string]immediateIntent
}

// compareAndSwap must commit the exact phase under the outbox lock before
// returning. A changed operation or pre-existing protected unknown is a refusal.
type immediateOperationStore interface {
	load() (immediateOperation, error)
	compareAndSwap(previous, next immediateOperation) error
}

type immediateDelivery interface {
	exchange(context.Context, []byte, immediateSelector, bool) (*immediateReceipt, error)
}

func deliverImmediateOnce(ctx context.Context, store immediateOperationStore, peer immediateDelivery) error {
	op, e := store.load()
	if e != nil {
		return e
	}
	if op.ReceiptEffect != "" {
		return nil
	}
	statusOnly := op.Attempted
	if !statusOnly {
		next := op
		next.Attempted = true
		// It is unsafe to call the peer before this succeeds, even if an interrupted
		// process will then need reconciliation for a request it never transmitted.
		if e = store.compareAndSwap(op, next); e != nil {
			return e
		}
		op = next
	}
	receipt, e := peer.exchange(ctx, op.Body, op.Selector, statusOnly)
	if e != nil {
		return e
	}
	if receipt == nil || !validDiscoveryDigest(receipt.Effect) {
		return errSingleWooDeltaPeerUnavailable
	}
	next := op
	next.ReceiptEffect = receipt.Effect
	return store.compareAndSwap(op, next)
}
