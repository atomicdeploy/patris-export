package server

import (
	"bytes"
	"encoding/json"
	"maps"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

// An update shares the existing cursor and one offered-frame reservation.
// Retain exact bytes until admission, then keep the last proven per-product
// head. The event, original creation bytes, and per-cursor receipts remain
// authoritative in the subscriber's admission ledger.
type sourceTrackedProductPending struct {
	Cursor   uint64                       `json:"cursor"`
	Revision sourceTrackedProductRevision `json:"update"`
	Frame    []byte                       `json:"frame_base64"`
}

type sourceTrackedProductStoredHead struct {
	sourceTrackedProductRevisionHead
	Cursor            uint64 `json:"cursor"`
	EventID           string `json:"event_id"`
	EventSHA          string `json:"event_sha256"`
	FrameSHA          string `json:"frame_sha256"`
	CaptureSnapshotID string `json:"capture_snapshot_id,omitempty"`
}

func (head sourceTrackedProductStoredHead) ack() sourceCreationStreamAck {
	return sourceCreationStreamAck{sourceCreationStreamSchema, "ack", head.Cursor, head.EventID, head.EventSHA, head.FrameSHA, "committed"}
}

func (p *sourceTrackedProductPending) ack() sourceCreationStreamAck {
	raw, _ := json.Marshal(p.Revision)
	return sourceCreationStreamAck{sourceCreationStreamSchema, "ack", p.Cursor, p.Revision.EventID, lifecycleHash(raw), lifecycleHash(p.Frame), "committed"}
}

func (p *sourceTrackedProductPending) valid(state sourceProductCreationsState) bool {
	if state.Stream == nil || !state.Stream.TelegramGranted || p.Cursor <= state.Stream.Acked || p.Cursor > state.Stream.Tail ||
		p.Revision.SourceID != state.SourceID || p.Revision.Dataset != state.Dataset ||
		!validDiscoveryDigest(p.Revision.Capture.SnapshotID) {
		return false
	}
	code := p.Revision.Code
	original := state.Seen[code]
	if original == nil || original.Delivery == nil || original.StreamSequence == 0 || original.StreamSequence > state.Stream.Acked ||
		p.Revision.Parent != (sourceTrackedProductParent{original.EventID, original.Delivery.EventSHA256}) {
		return false
	}
	var prior sourceTrackedProductRevisionHead
	if original.TrackedHead != nil {
		prior = original.TrackedHead.sourceTrackedProductRevisionHead
	} else {
		var err error
		prior, err = sourceTrackedProductFirstHead(code, original)
		if err != nil {
			return false
		}
	}
	before, e1 := time.Parse(time.RFC3339Nano, prior.GeneratedAt)
	at, e2 := time.Parse(time.RFC3339Nano, p.Revision.Current.GeneratedAt)
	if p.Revision.Previous != prior || e1 != nil || e2 != nil || !at.After(before) ||
		!validDiscoveryDigest(p.Revision.Current.SourceRevision) || !validDiscoveryDigest(p.Revision.Current.RecordHash) {
		return false
	}
	expected, err := sourceTrackedProductUpdateFrameBytes(p.Cursor, &p.Revision)
	return err == nil && bytes.Equal(expected, p.Frame)
}

// This staged admission seam has no production observer caller. The future
// maintained watcher must be explicitly opted in with the matching subscriber
// and only use fully validated local Patris observations. No send/no edit is
// implied by a reservation or stream ACK.
func (outbox *sourceDeliveryOutbox) reserveTrackedProductRevision(enabled bool, code string, snapshot *canonical.Envelope) (bool, error) {
	if !enabled {
		return false, nil
	}
	if snapshot == nil || snapshot.EventType != "snapshot" {
		return false, errSourceProductLifecycleScope
	}
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	journal, ok := outbox.creationStreamLocked()
	if !ok {
		return false, errSourceProductLifecycleScope
	}
	state := journal.state
	if state.TrackedPending != nil {
		return false, nil
	}
	var prior *sourceTrackedProductRevisionHead
	if record := state.Seen[code]; record != nil && record.TrackedHead != nil {
		prior = &record.TrackedHead.sourceTrackedProductRevisionHead
	}
	revision, err := prepareSourceTrackedProductRevision(enabled, state, code, prior, snapshot)
	if err != nil || revision == nil {
		return false, err
	}
	if state.Stream.Tail == ^uint64(0) {
		return false, errSourceProductLifecycleScope
	}
	stream := *state.Stream
	stream.Tail++
	frame, err := sourceTrackedProductUpdateFrameBytes(stream.Tail, revision)
	if err != nil || len(frame) > 32<<10 {
		return false, errSourceProductLifecycleScope
	}
	state.Stream = &stream
	state.TrackedPending = &sourceTrackedProductPending{stream.Tail, *revision, frame}
	if err := journal.persist(state); err != nil {
		return false, err
	}
	outbox.signalCreationStream()
	return true, nil
}

func (state sourceProductCreationsState) withTrackedProductAck(ack sourceCreationStreamAck, trackWooEvidence bool) sourceProductCreationsState {
	pending := state.TrackedPending
	code := pending.Revision.Code
	record := *state.Seen[code]
	record.TrackedHead = &sourceTrackedProductStoredHead{
		sourceTrackedProductRevisionHead: pending.Revision.Current,
		Cursor:                           ack.Cursor,
		EventID:                          ack.EventID,
		EventSHA:                         ack.EventSHA,
		FrameSHA:                         ack.FrameSHA,
	}
	if trackWooEvidence {
		record.TrackedHead.CaptureSnapshotID = pending.Revision.Capture.SnapshotID
	}
	state.Seen = maps.Clone(state.Seen)
	state.Seen[code] = &record
	state.TrackedPending = nil
	return state
}
