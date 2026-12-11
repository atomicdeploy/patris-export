package server

import (
	"encoding/json"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

// sourceNativeCatalogHead is the last exact local raw view with positive
// receiver custody. Its wire input may have been a delta; the full raw view
// still has the same revision, independently reconstructed by the receiver.
// This does not claim that a newer out-of-band writer has not advanced it.
type sourceNativeCatalogHead struct {
	Input        sourceDeliveryContractIdentity `json:"input"`
	SnapshotJSON string                         `json:"snapshot_json"`
}

func newNativeCatalogHead(input, snapshot *canonical.Envelope) (*sourceNativeCatalogHead, error) {
	if input == nil || snapshot == nil || !input.Source.SameIdentity(snapshot.Source) || input.GeneratedAt != snapshot.GeneratedAt {
		return nil, errSourceProductLifecycleScope
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil {
		return nil, errSourceProductLifecycleScope
	}
	head := &sourceNativeCatalogHead{Input: continuationIdentity(input), SnapshotJSON: string(encoded)}
	if !head.valid() {
		return nil, errSourceProductLifecycleScope
	}
	return head, nil
}

func (head *sourceNativeCatalogHead) snapshot() (*canonical.Envelope, bool) {
	if head == nil || len(head.SnapshotJSON) == 0 || len(head.SnapshotJSON) > canonical.MaxSnapshotBytes {
		return nil, false
	}
	if _, ok := continuationTime(head.Input); !ok {
		return nil, false
	}
	snapshot, _, err := canonical.VerifySnapshotJSON([]byte(head.SnapshotJSON))
	return snapshot, err == nil && snapshot != nil && snapshot.Source.SameIdentity(head.Input.Source) && snapshot.GeneratedAt == head.Input.GeneratedAt
}

func (head *sourceNativeCatalogHead) valid() bool {
	_, ok := head.snapshot()
	return ok
}

func (head *sourceNativeCatalogHead) accepts(next *sourceNativeCatalogHead) bool {
	if next == nil || head == nil {
		return true
	}
	if head.Input == next.Input {
		return head.SnapshotJSON == next.SnapshotJSON
	}
	prev, prevOK := continuationTime(head.Input)
	at, nextOK := continuationTime(next.Input)
	return prevOK && nextOK && at.After(prev)
}

func (rt *protectedCreationLinkRuntime) initialCatalogHead(watched *canonical.Envelope) (*sourceNativeCatalogHead, error) {
	if !rt.matchesBaseline(watched) {
		return nil, errSourceProductLifecycleScope
	}
	at, _ := time.Parse(time.RFC3339Nano, rt.baseline.GeneratedAt)
	original, err := canonical.RetimeSnapshot(watched, at)
	if err != nil || original.EventID != rt.baseline.EventID {
		return nil, errSourceProductLifecycleScope
	}
	return newNativeCatalogHead(original, original)
}

func nativeCatalogReceiptComplete(result updateout.DeliveryResult, input *canonical.Envelope) bool {
	if result.Delivery == nil || input == nil {
		return false
	}
	r := result.Delivery
	return result.HTTPStatus >= 200 && result.HTTPStatus < 300 && r.Status == "complete" && !result.Retryable &&
		r.EventID == input.EventID && r.InputSource.SameIdentity(input.Source) && r.PendingProducts == 0 && r.DeferredProducts == 0 &&
		r.DeferredMissing == 0 && r.DeferredAmbiguous == 0
}

// Pin (or invalidate) the raw view before releasing a catalog slot. If the
// journal write fails, the held active identity remains available for an
// exact readback. A crash between journal and slot commits is harmless: an
// identical receipt is idempotent and cannot authorize a new write.
func (outbox *sourceDeliveryOutbox) retainNativeCatalogHeadLocked(entry sourceDeliveryOutboxEntry, fullyApplied bool) error {
	journal := outbox.productCreations
	if journal == nil || journal.lifecycle == nil || journal.lifecycle.native == nil {
		return nil
	}
	candidate := journal.state
	if !fullyApplied {
		if candidate.NativeHead == nil {
			return nil
		}
		candidate.NativeHead = nil
		return journal.persist(candidate)
	}
	next, err := newNativeCatalogHead(sourceDeliveryEntryContract(&entry), entry.Event.SnapshotContract)
	if err != nil || !candidate.NativeHead.accepts(next) {
		return errSourceProductLifecycleScope
	}
	if candidate.NativeHead != nil && *candidate.NativeHead == *next {
		return nil
	}
	candidate.NativeHead = next
	return journal.persist(candidate)
}

// The existing manual/Excel delivery lane may still send known rows, but it
// must not interleave with a protected source write or allow a stale retained
// raw head to survive an unknown manual outcome.
func (outbox *sourceDeliveryOutbox) beginNativeManualCatalog(input *canonical.Envelope) bool {
	if outbox == nil || input == nil {
		return false
	}
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if outbox.protectedInFlight || outbox.state.Active != nil || !outbox.ordinaryCatalogAllowedWithCreationLinkLocked(input) {
		return false
	}
	if err := outbox.retainNativeCatalogHeadLocked(sourceDeliveryOutboxEntry{}, false); err != nil {
		return false
	}
	outbox.protectedInFlight = true
	return true
}

func (outbox *sourceDeliveryOutbox) finishNativeManualCatalog(input, snapshot *canonical.Envelope, result updateout.DeliveryResult, dispatchErr error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	defer outbox.signal()
	outbox.protectedInFlight = false
	if dispatchErr != nil || !nativeCatalogReceiptComplete(result, input) {
		return
	}
	journal := outbox.productCreations
	if next, err := newNativeCatalogHead(input, snapshot); err == nil {
		candidate := journal.state
		candidate.NativeHead = next
		// The previous raw head was already durably invalidated. Failure is
		// conservative: a later burst cannot use an unrecorded receipt.
		_ = journal.persist(candidate)
	}
}
