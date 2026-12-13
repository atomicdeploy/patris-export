package server

import (
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"time"
)

const nativePatrisOrderCreated = "patris.order.created"
const nativePatrisOrderDocumentLimit = 32768
const nativePatrisOrderCustodyLimit = 4096

var errNativePatrisOrderCustody = errors.New("native_patris_order_custody_unavailable")

// Internal contract for a protected, complete, same-fiscal-book reader. These
// are not inputs from the product WebSocket, a folder scan, OCR or Woo. A
// trusted reader must independently establish native document finality and
// correction history before constructing a snapshot.
type nativePatrisOrderScope struct {
	BookSHA   string `json:"book_sha256"`
	FiscalSHA string `json:"fiscal_sha256"`
}

type nativePatrisOrderDocument struct {
	FormalID    string `json:"formal_id"`
	Factor      string `json:"factor"`
	BusinessDay string `json:"business_day"` // 1405-08-03, Jalali, as provided by the verified reader
}

type nativePatrisOrderCandidate struct {
	Document      nativePatrisOrderDocument
	NativeType    string // independently qualified: 1 sale, -1 retired, 19 preinvoice, hold
	FirstRecord   uint64
	LastRecord    uint64
	Revision      string // exact revision of the qualified active native rows
	HasCorrection bool
}

type nativePatrisOrderSnapshot struct {
	Scope      nativePatrisOrderScope
	Complete   bool
	ObservedAt time.Time
	HighRecord uint64 // watermark of the complete coherent book, not the last selected sale
	Candidates []nativePatrisOrderCandidate
}

type nativePatrisOrderEvent struct {
	Kind        string                    `json:"kind"`
	EventID     string                    `json:"event_id"`
	SourceID    string                    `json:"source_id"`
	Scope       nativePatrisOrderScope    `json:"scope"`
	Document    nativePatrisOrderDocument `json:"document"`
	Revision    string                    `json:"revision"`
	FirstRecord uint64                    `json:"first_record"`
	LastRecord  uint64                    `json:"last_record"`
	CapturedAt  time.Time                 `json:"captured_at"`
}

type nativePatrisOrderEntry struct {
	// Flatten this validated identity so the existing four-level journal
	// object bound remains intact. Wire evidence inside Raw stays opaque.
	nativePatrisOrderDocument
	Reason string `json:"reason"`
	// Exact capture bytes are private custody, not an offer or Telegram evidence.
	Raw    string `json:"event_json,omitempty"`
	RawSHA string `json:"event_sha256,omitempty"`
}

type nativePatrisOrderState struct {
	Scope     nativePatrisOrderScope            `json:"scope"`
	FloorAt   time.Time                         `json:"floor_at"`
	FloorHigh uint64                            `json:"floor_record"`
	LastAt    time.Time                         `json:"observed_at"`
	LastHigh  uint64                            `json:"observed_record"`
	Seen      map[string]nativePatrisOrderEntry `json:"seen"`
}

func (scope nativePatrisOrderScope) valid() bool {
	return validDiscoveryDigest(scope.BookSHA) && validDiscoveryDigest(scope.FiscalSHA)
}

func nativeOrderNumber(s string) bool {
	if len(s) == 0 || len(s) > 16 {
		return false
	}
	n, err := strconv.ParseUint(s, 10, 64)
	return err == nil && n > 0 && strconv.FormatUint(n, 10) == s
}

func (doc nativePatrisOrderDocument) valid() bool {
	d := doc.BusinessDay
	if !nativeOrderNumber(doc.FormalID) || !nativeOrderNumber(doc.Factor) || len(d) != 10 || d[4] != '-' || d[7] != '-' {
		return false
	}
	// Source parser owns full calendar validation. Here reject noncanonical
	// representations without rewriting alternate dates into one identity.
	for i := range len(d) {
		if i != 4 && i != 7 && (d[i] < '0' || d[i] > '9') {
			return false
		}
	}
	year, _ := strconv.Atoi(d[:4])
	month, _ := strconv.Atoi(d[5:7])
	day, _ := strconv.Atoi(d[8:])
	return year >= 1300 && year <= 1600 && month >= 1 && month <= 12 && day >= 1 &&
		(day <= 30 || (day == 31 && month <= 6))
}

func nativeOrderID(source string, scope nativePatrisOrderScope, doc nativePatrisOrderDocument) string {
	// Formal document identity is independent from revision, PDF attachment,
	// Telegram, and any Woo order ID. A conflicting factor/date fails closed.
	b, _ := json.Marshal([4]string{source, scope.BookSHA, scope.FiscalSHA, doc.FormalID})
	return lifecycleHash(append([]byte(nativePatrisOrderCreated+"\x00"), b...))
}

func (candidate nativePatrisOrderCandidate) valid(high uint64) bool {
	if candidate.FirstRecord == 0 || candidate.LastRecord < candidate.FirstRecord || candidate.LastRecord > high {
		return false
	}
	switch candidate.NativeType {
	case "19":
		return candidate.Document.FormalID == "" || candidate.Document.FormalID == "0"
	case "1":
		return candidate.Document.valid() && validDiscoveryDigest(candidate.Revision)
	case "-1", "hold":
		return candidate.Document.valid()
	default:
		return false
	}
}

func (orders *nativePatrisOrderState) valid(source string) bool {
	if orders == nil || !orders.Scope.valid() || orders.FloorAt.IsZero() || orders.LastAt.Before(orders.FloorAt) ||
		orders.LastHigh < orders.FloorHigh || orders.Seen == nil || len(orders.Seen) > nativePatrisOrderDocumentLimit {
		return false
	}
	captures := 0
	for key, entry := range orders.Seen {
		if !entry.nativePatrisOrderDocument.valid() || key != nativeOrderID(source, orders.Scope, entry.nativePatrisOrderDocument) {
			return false
		}
		switch entry.Reason {
		case "baseline", "historical", "correction", "authority_hold":
			if entry.Raw != "" || entry.RawSHA != "" {
				return false
			}
		case "captured":
			captures++
			var event nativePatrisOrderEvent
			if len(entry.Raw) > 2048 || entry.RawSHA != lifecycleHash([]byte(entry.Raw)) ||
				json.Unmarshal([]byte(entry.Raw), &event) != nil {
				return false
			}
			raw, err := json.Marshal(event)
			if err != nil || string(raw) != entry.Raw || event.Kind != nativePatrisOrderCreated ||
				event.EventID != key || event.SourceID != source || event.Scope != orders.Scope || event.Document != entry.nativePatrisOrderDocument ||
				!validDiscoveryDigest(event.Revision) || !event.CapturedAt.After(orders.FloorAt) || event.CapturedAt.After(orders.LastAt) ||
				event.FirstRecord <= orders.FloorHigh || event.LastRecord < event.FirstRecord || event.LastRecord > orders.LastHigh {
				return false
			}
		default:
			return false
		}
	}
	return captures <= nativePatrisOrderCustodyLimit
}

// recordNativePatrisOrders only implements the commit-before-I/O boundary.
// The protected reader establishes same-book coherence and silently seeds
// the baseline once. Capture never allocates a cursor or grants an effect.
func (outbox *sourceDeliveryOutbox) recordNativePatrisOrders(approved nativePatrisOrderScope, snapshot nativePatrisOrderSnapshot, baseline bool) (int, error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()

	journal := outbox.productCreations
	if journal == nil || journal.state.Schema != sourceProductCreationLinkSchema || journal.state.Stream == nil ||
		!approved.valid() || snapshot.Scope != approved || !snapshot.Complete || snapshot.ObservedAt.IsZero() ||
		len(snapshot.Candidates) > nativePatrisOrderDocumentLimit {
		return 0, errNativePatrisOrderCustody
	}
	previous := journal.state.NativeOrders
	if (previous == nil) != baseline || previous != nil && (previous.Scope != approved ||
		!snapshot.ObservedAt.After(previous.LastAt) || snapshot.HighRecord < previous.LastHigh) {
		return 0, errNativePatrisOrderCustody
	}
	next := nativePatrisOrderState{
		Scope: approved, FloorAt: snapshot.ObservedAt.UTC(), FloorHigh: snapshot.HighRecord,
		LastAt: snapshot.ObservedAt.UTC(), LastHigh: snapshot.HighRecord,
		Seen: make(map[string]nativePatrisOrderEntry),
	}
	if previous != nil {
		next.FloorAt, next.FloorHigh, next.Seen = previous.FloorAt, previous.FloorHigh, maps.Clone(previous.Seen)
	}
	docs := slices.Clone(snapshot.Candidates)
	slices.SortFunc(docs, func(a, b nativePatrisOrderCandidate) int {
		if a.FirstRecord < b.FirstRecord {
			return -1
		}
		if a.FirstRecord > b.FirstRecord {
			return 1
		}
		return 0
	})
	seenThisRead := make(map[string]bool)
	added := 0
	for _, doc := range docs {
		if !doc.valid(snapshot.HighRecord) {
			return 0, errNativePatrisOrderCustody
		}
		if doc.NativeType == "19" {
			continue
		}
		key := nativeOrderID(journal.state.SourceID, approved, doc.Document)
		if seenThisRead[key] {
			return 0, errNativePatrisOrderCustody
		}
		seenThisRead[key] = true
		if old, ok := next.Seen[key]; ok {
			if old.nativePatrisOrderDocument != doc.Document && old.Reason != "authority_hold" && doc.NativeType != "hold" {
				return 0, errNativePatrisOrderCustody
			}
			continue
		}
		entry := nativePatrisOrderEntry{nativePatrisOrderDocument: doc.Document}
		switch {
		case doc.NativeType == "hold":
			entry.Reason = "authority_hold"
		case baseline:
			entry.Reason = "baseline"
		case doc.NativeType != "1" || doc.HasCorrection:
			entry.Reason = "correction"
		case doc.FirstRecord <= previous.LastHigh:
			entry.Reason = "historical"
		default:
			raw, err := json.Marshal(nativePatrisOrderEvent{nativePatrisOrderCreated, key, journal.state.SourceID, approved,
				doc.Document, doc.Revision, doc.FirstRecord, doc.LastRecord, next.LastAt})
			if err != nil {
				return 0, errNativePatrisOrderCustody
			}
			entry.Reason, entry.Raw, entry.RawSHA = "captured", string(raw), lifecycleHash(raw)
			added++
		}
		next.Seen[key] = entry
	}
	candidate := journal.state
	candidate.NativeOrders = &next
	if err := journal.persist(candidate); err != nil {
		return 0, err
	}
	if added != 0 && journal.lifecycle != nil && journal.lifecycle.stream != nil &&
		journal.lifecycle.stream.nativeOrderScope == approved {
		outbox.signalCreationStream()
	}
	return added, nil
}
