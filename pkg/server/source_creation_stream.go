package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"strings"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const sourceCreationStreamSchema = "patris.product-creation-stream.v1"

type sourceCreationStreamConfig struct {
	consumerID            string
	tokenEnv              string
	notifyTelegram        bool
	trackUpdates          bool
	trackWooEvidence      bool
	stageTrackedWoo       bool
	trackStockReorder     bool
	nativeOrderScope      nativePatrisOrderScope
	nativeInvoicePDFScope string
}

func lifecycleStreamEnabled(cfg updateout.Config) bool {
	return cfg.LifecycleStream != nil && cfg.LifecycleStream.Enabled
}

func lifecycleStreamTelegramRequested(cfg updateout.Config) bool {
	return cfg.LifecycleStream != nil && cfg.LifecycleStream.NotifyTelegram
}

func creationStreamChannelsMatch(channels []string, telegram bool) bool {
	if telegram {
		return len(channels) == 1 && channels[0] == "telegram"
	}
	return len(channels) == 0
}

func sameCreationStreamConfig(left, right *updateout.LifecycleStreamConfig) bool {
	if left == nil || right == nil {
		return left == right
	}
	return *left == *right
}

func protectedCreationStreamConfig(cfg appconfig.Config) (*sourceCreationStreamConfig, error) {
	delivery := updateout.Normalize(cfg.SendUpdates)
	if !lifecycleStreamEnabled(delivery) {
		if lifecycleStreamTelegramRequested(delivery) || (delivery.LifecycleStream != nil &&
			(delivery.LifecycleStream.TrackUpdates || delivery.LifecycleStream.TrackWooEvidence || delivery.LifecycleStream.StageTrackedWoo || delivery.LifecycleStream.TrackStockReorder ||
				delivery.LifecycleStream.NativeOrderBookSHA != "" || delivery.LifecycleStream.NativeOrderFiscalYear != "" || delivery.LifecycleStream.StreamNativeOrders ||
				delivery.LifecycleStream.NativeInvoicePDFDirectory != "" || delivery.LifecycleStream.NativeInvoicePDFScopeSHA != "" ||
				delivery.LifecycleStream.StreamNativeInvoicePDFs)) {
			return nil, errSourceProductLifecycleScope
		}
		return nil, nil
	}
	stream := delivery.LifecycleStream
	orderScope, orderEnrolled, err := nativePatrisOrderEnrollment(stream)
	if err != nil || (stream.StreamNativeOrders && !orderEnrolled) {
		return nil, errSourceProductLifecycleScope
	}
	if _, pdfEnrolled, err := nativePDFEnrollment(stream); err != nil || (stream.StreamNativeInvoicePDFs && !pdfEnrolled) {
		return nil, errSourceProductLifecycleScope
	}
	if !creationLinkEnabled(delivery) || (stream.TrackUpdates && !stream.NotifyTelegram) ||
		(stream.TrackWooEvidence && !stream.TrackUpdates) || (stream.StageTrackedWoo && !stream.TrackWooEvidence) ||
		!validLifecycleText(stream.ConsumerID) || !portableEnvironmentReference(stream.TokenEnv) ||
		strings.EqualFold(stream.TokenEnv, delivery.ProductSyncSecretEnv) ||
		strings.EqualFold(stream.TokenEnv, cfg.Canonical.Pricing.Digitalogic.BearerTokenEnv) {
		return nil, errSourceProductLifecycleScope
	}
	if stream.StageTrackedWoo {
		if _, err := commandEndpoints(cfg); err != nil {
			return nil, errSourceProductLifecycleScope // never fall back to ordinary HTTPS or catalog command
		}
	}
	config := &sourceCreationStreamConfig{consumerID: stream.ConsumerID, tokenEnv: stream.TokenEnv, notifyTelegram: stream.NotifyTelegram,
		trackUpdates: stream.TrackUpdates, trackWooEvidence: stream.TrackWooEvidence, stageTrackedWoo: stream.StageTrackedWoo,
		trackStockReorder: stream.TrackStockReorder}
	if stream.StreamNativeOrders {
		config.nativeOrderScope = orderScope
	}
	if stream.StreamNativeInvoicePDFs {
		config.nativeInvoicePDFScope = stream.NativeInvoicePDFScopeSHA
	}
	source, owner, ok := protectedCreationLinkCredentials(cfg)
	token := config.token()
	if !ok || (config.trackWooEvidence && len(source) < 32) || token == "" || secureTokenEqual(token, source) || secureTokenEqual(token, owner) {
		return nil, errSourceProductLifecycleScope
	}
	return config, nil
}

func (config *sourceCreationStreamConfig) token() string {
	token := os.Getenv(config.tokenEnv)
	if len(token) < 32 || len(token) > 1024 {
		return ""
	}
	for _, byteValue := range []byte(token) {
		if byteValue < 33 || byteValue > 126 {
			return ""
		}
	}
	return token
}

// This state is part of the same atomic journal commit as the first capture.
// The one offered frame is reserved BEFORE any network write. Restart can
// reconcile that exact reservation, never build a new admission from it.
type sourceCreationStreamState struct {
	ConsumerID      string                   `json:"consumer_id"`
	TelegramGranted bool                     `json:"telegram_granted,omitempty"`
	Tail            uint64                   `json:"last_sequence"`
	Acked           uint64                   `json:"acknowledged_sequence"`
	OfferedFrameSHA string                   `json:"offered_frame_sha256,omitempty"`
	LastReceipt     *sourceCreationStreamAck `json:"last_receipt,omitempty"`
}

type sourceCreationStreamAck struct {
	Schema         string `json:"schema"`
	Type           string `json:"type"`
	Cursor         uint64 `json:"cursor,string"`
	EventID        string `json:"event_id"`
	EventSHA       string `json:"event_sha256"`
	FrameSHA       string `json:"frame_sha256"`
	AdmissionState string `json:"admission_state"`
}

func (ack sourceCreationStreamAck) matches(record *sourceProductCreation, frameSHA string) bool {
	return ack.Type == "ack" && ack.AdmissionState == "committed" && ack.matchesOffer(record, frameSHA)
}

func (ack sourceCreationStreamAck) matchesOffer(record *sourceProductCreation, frameSHA string) bool {
	return record != nil && record.Delivery != nil &&
		ack.Schema == sourceCreationStreamSchema &&
		ack.Cursor != 0 && ack.Cursor == record.StreamSequence && ack.EventID == record.EventID &&
		ack.EventSHA == record.Delivery.EventSHA256 && ack.FrameSHA == frameSHA &&
		validDiscoveryDigest("sha256:"+ack.FrameSHA)
}

func validSourceCreationStream(state sourceProductCreationsState) bool {
	stream := state.Stream
	if stream == nil {
		if state.TrackedPending != nil || state.StockReorder != nil || state.NativeOrderStream != nil || state.NativeInvoicePDFStream != nil {
			return false
		}
		for _, record := range state.Seen {
			if record != nil && (record.StreamSequence != 0 || record.TrackedHead != nil || record.TrackedObserved != nil ||
				record.TrackedQueued != nil || record.TrackedCatalog != nil) {
				return false
			}
		}
		return true
	}
	if state.Schema != sourceProductCreationLinkSchema || !validLifecycleText(stream.ConsumerID) ||
		stream.Acked > stream.Tail || (stream.Acked == 0) != (stream.LastReceipt == nil) ||
		(stream.OfferedFrameSHA != "" && (stream.Acked == stream.Tail || !validDiscoveryDigest("sha256:"+stream.OfferedFrameSHA))) {
		return false
	}
	ordinals := make(map[uint64]bool)
	lastMatched := stream.LastReceipt == nil
	var count uint64
	for _, record := range state.Seen {
		if record == nil {
			continue
		}
		if record.StreamSequence == 0 || record.StreamSequence > stream.Tail || ordinals[record.StreamSequence] {
			return false
		}
		ordinals[record.StreamSequence] = true
		count++
		if record.TrackedCatalog != nil && (!stream.TelegramGranted || !record.TrackedCatalog.valid()) {
			return false
		}
		if (record.TrackedObserved != nil || record.TrackedQueued != nil) && (!stream.TelegramGranted ||
			(record.TrackedObserved != nil && !record.TrackedObserved.valid()) ||
			(record.TrackedQueued != nil && (record.TrackedObserved == nil || !record.TrackedQueued.valid() || trackedObservationAfter(record.TrackedQueued, record.TrackedObserved)))) {
			return false
		}
		if record.StreamSequence == stream.Acked {
			lastMatched = stream.LastReceipt.matches(record, stream.LastReceipt.FrameSHA)
		}
		if head := record.TrackedHead; head != nil {
			if record.Witness == nil {
				return false
			}
			at, e1 := time.Parse(time.RFC3339Nano, head.GeneratedAt)
			first, e2 := time.Parse(time.RFC3339Nano, record.Witness.GeneratedAt)
			if !stream.TelegramGranted || head.Cursor <= record.StreamSequence || head.Cursor > stream.Acked ||
				ordinals[head.Cursor] || head.Revision == 0 || head.Revision > head.Cursor-record.StreamSequence ||
				head.Revision > ^uint64(0)-count || e1 != nil || e2 != nil || !at.After(first) ||
				!validDiscoveryDigest(head.SourceRevision) || !validDiscoveryDigest(head.RecordHash) || !validDiscoveryDigest(head.FactsSHA) ||
				!validDiscoveryDigest("sha256:"+head.EventID) || !validDiscoveryDigest("sha256:"+head.EventSHA) ||
				!validDiscoveryDigest("sha256:"+head.FrameSHA) || (head.CaptureSnapshotID != "" && !validDiscoveryDigest(head.CaptureSnapshotID)) || head.EventID == record.EventID {
				return false
			}
			ordinals[head.Cursor] = true
			count += head.Revision
			if head.Cursor == stream.Acked {
				lastMatched = head.ack() == *stream.LastReceipt
			}
		}
	}
	if pending := state.TrackedPending; pending != nil {
		if count == ^uint64(0) || ordinals[pending.Cursor] || !pending.valid(state) ||
			(pending.Cursor == stream.Acked+1 && stream.OfferedFrameSHA != "" &&
				stream.OfferedFrameSHA != lifecycleHash(pending.Frame)) {
			return false
		}
		ordinals[pending.Cursor] = true
		count++
	}
	if stock := state.StockReorder; stock != nil {
		if !stock.valid(state) || stock.AckCount > ^uint64(0)-count {
			return false
		}
		count += stock.AckCount
		if ack := stock.LastAck; ack != nil {
			if ordinals[ack.Cursor] {
				return false
			}
			if ack.Cursor == stream.Acked {
				lastMatched = *ack == *stream.LastReceipt
			}
			ordinals[ack.Cursor] = true
		}
		if pending := stock.Pending; pending != nil {
			if count == ^uint64(0) || ordinals[pending.Cursor] {
				return false
			}
			ordinals[pending.Cursor] = true
			count++
		}
	}
	if order := state.NativeOrderStream; order != nil {
		if state.NativeOrders == nil || len(order.Received) > nativePatrisOrderCustodyLimit ||
			(order.Pending == nil && len(order.Received) == 0) || uint64(len(order.Received)) > ^uint64(0)-count {
			return false
		}
		for id, receipt := range order.Received {
			entry, exact := state.NativeOrders.Seen[id]
			if !exact || entry.Reason != "captured" || receipt.Cursor == 0 || receipt.Cursor > stream.Acked ||
				ordinals[receipt.Cursor] || !validDiscoveryDigest("sha256:"+receipt.FrameSHA) {
				return false
			}
			ordinals[receipt.Cursor] = true
			if receipt.Cursor == stream.Acked {
				lastMatched = *stream.LastReceipt == (sourceCreationStreamAck{sourceCreationStreamSchema, "ack", receipt.Cursor,
					id, entry.RawSHA, receipt.FrameSHA, "committed"})
			}
		}
		count += uint64(len(order.Received))
		if pending := order.Pending; pending != nil {
			ack, valid := pending.receipt(state.NativeOrders)
			_, completed := order.Received[pending.EventID]
			if !valid || completed || count == ^uint64(0) || ordinals[pending.Cursor] ||
				pending.Cursor != stream.Acked+1 || pending.Cursor > stream.Tail || stream.OfferedFrameSHA != ack.FrameSHA {
				return false
			}
			ordinals[pending.Cursor] = true
			count++
		}
	}
	if pdf := state.NativeInvoicePDFStream; pdf != nil {
		if state.NativeInvoicePDFs == nil || len(pdf.Received) > nativeInvoicePDFEntries ||
			(pdf.Pending == nil && len(pdf.Received) == 0) || uint64(len(pdf.Received)) > ^uint64(0)-count {
			return false
		}
		for digest, receipt := range pdf.Received {
			event, raw, exact := nativePDFReadyEvent(state.NativeInvoicePDFs, state.SourceID, digest)
			if !exact || receipt.Cursor == 0 || receipt.Cursor > stream.Acked || ordinals[receipt.Cursor] ||
				!validDiscoveryDigest("sha256:"+receipt.FrameSHA) {
				return false
			}
			ordinals[receipt.Cursor] = true
			if receipt.Cursor == stream.Acked {
				lastMatched = *stream.LastReceipt == (sourceCreationStreamAck{sourceCreationStreamSchema, "ack", receipt.Cursor,
					event.EventID, lifecycleHash([]byte(raw)), receipt.FrameSHA, "committed"})
			}
		}
		count += uint64(len(pdf.Received))
		if pending := pdf.Pending; pending != nil {
			ack, valid := pending.receipt(state)
			_, completed := pdf.Received[pending.Digest]
			if !valid || completed || count == ^uint64(0) || ordinals[pending.Cursor] ||
				pending.Cursor != stream.Acked+1 || pending.Cursor > stream.Tail || stream.OfferedFrameSHA != ack.FrameSHA {
				return false
			}
			count++
		}
	}
	return lastMatched && count == stream.Tail
}

func (state sourceProductCreationsState) streamRecord(sequence uint64) (string, *sourceProductCreation) {
	for code, record := range state.Seen {
		if record != nil && record.StreamSequence == sequence {
			return code, record
		}
	}
	return "", nil
}

type sourceCreationStreamFrame struct {
	Schema     string                       `json:"schema"`
	Type       string                       `json:"type"`
	Cursor     uint64                       `json:"cursor,string"`
	Original   sourceLifecycleRequest       `json:"original"`
	Capture    sourceCreationLinkCapture    `json:"capture"`
	RecordHash string                       `json:"record_hash"`
	Product    *sourceCreationStreamProduct `json:"product"`
}

type sourceCreationStreamStatus struct {
	Schema   string `json:"schema"`
	Type     string `json:"type"`
	Cursor   uint64 `json:"cursor,string"`
	EventID  string `json:"event_id"`
	EventSHA string `json:"event_sha256"`
	FrameSHA string `json:"frame_sha256"`
}

func (outbox *sourceDeliveryOutbox) signalCreationStream() {
	select {
	case outbox.streamWake <- struct{}{}:
	default:
	}
}

func (outbox *sourceDeliveryOutbox) creationStreamLocked() (*sourceProductCreations, bool) {
	journal := outbox.productCreations
	return journal, outbox.streamWake != nil && journal != nil && journal.lifecycle != nil &&
		journal.lifecycle.stream != nil && journal.state.Stream != nil
}

func sourceCreationFrameBytes(code string, record *sourceProductCreation) ([]byte, error) {
	item := sourceCreationLinkForRecord(code, record)
	facts, valid := decodeSourceCreationPublicFacts(record.Witness.PublicFactsJSON)
	if !valid {
		return nil, errSourceProductLifecycleScope
	}
	product := sourceCreationStreamProduct{sourceCreationPublicFacts: *facts}
	if record.Witness.StaffFactsJSON != "" || record.Witness.StaffFactsSHA != "" {
		staff, valid := record.Witness.streamStaffFacts()
		row, exact := record.Witness.privateFirstRecord(code)
		if !valid || !exact || (staff.CategoryCode != "" && staff.CategoryCode != row.CategoryCode) ||
			(staff.Serial != "" && (staff.Serial != row.Serial || !validRecordedCreationSerial(staff.Serial, code))) {
			return nil, errSourceProductLifecycleScope
		}
		product.CategoryCode, product.CategoryName, product.Serial = staff.CategoryCode, staff.CategoryName, staff.Serial
	}
	raw, err := json.Marshal(sourceCreationStreamFrame{sourceCreationStreamSchema, "creation", record.StreamSequence, item.Event, item.Capture, item.RecordHash, &product})
	if err != nil || len(raw) > 32<<10 {
		return nil, errSourceProductLifecycleScope
	}
	return raw, nil
}

// The socket loop calls this once for the current cursor. Reconnect starts
// with the selector, not another admission or an implicit frame replay.
func (outbox *sourceDeliveryOutbox) nextCreationStreamFrame() (raw []byte, receiptOnly bool, err error) {
	return outbox.nextCreationStreamFrameForConsumer(true)
}

func (outbox *sourceDeliveryOutbox) nextCreationStreamFrameForConsumer(tracked bool) (raw []byte, receiptOnly bool, err error) {
	return outbox.nextCreationStreamFrameForCapabilities(tracked, false)
}

func (outbox *sourceDeliveryOutbox) nextCreationStreamFrameForCapabilities(tracked, reorder bool) (raw []byte, receiptOnly bool, err error) {
	return outbox.nextCreationStreamFrameForNegotiated(tracked, reorder, false)
}

func (outbox *sourceDeliveryOutbox) nextCreationStreamFrameForNegotiated(tracked, reorder, orders bool) (raw []byte, receiptOnly bool, err error) {
	return outbox.nextCreationStreamFrameWithInvoices(tracked, reorder, orders, false)
}

func (outbox *sourceDeliveryOutbox) nextCreationStreamFrameWithInvoices(tracked, reorder, orders, invoices bool) (raw []byte, receiptOnly bool, err error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	journal, ok := outbox.creationStreamLocked()
	if !ok {
		return nil, false, errSourceProductLifecycleScope
	}
	stream := journal.state.Stream
	if pending := journal.state.nativeInvoicePDFStreamPending(); pending != nil {
		ack, exact := pending.receipt(journal.state)
		if !exact || ack.Cursor != stream.Acked+1 || stream.OfferedFrameSHA != ack.FrameSHA {
			return nil, false, errNativeInvoicePDF
		}
		raw, err := json.Marshal(sourceCreationStreamStatus{sourceCreationStreamSchema, "receipt_required", ack.Cursor,
			ack.EventID, ack.EventSHA, ack.FrameSHA})
		return raw, true, err
	}
	if pending := journal.state.nativePatrisOrderStreamPending(); pending != nil {
		// Exact receipt reconciliation is not a new order admission and
		// cannot be disabled by removing the capability or producer flag.
		ack, exact := pending.receipt(journal.state.NativeOrders)
		if !exact || ack.Cursor != stream.Acked+1 || stream.OfferedFrameSHA != ack.FrameSHA {
			return nil, false, errNativePatrisOrderCustody
		}
		raw, err := json.Marshal(sourceCreationStreamStatus{sourceCreationStreamSchema, "receipt_required", ack.Cursor,
			ack.EventID, ack.EventSHA, ack.FrameSHA})
		return raw, true, err
	}
	stock := journal.state.StockReorder
	if stock != nil && stock.Pending != nil {
		if !reorder {
			return nil, false, nil
		}
		ack, _, exact := stock.Pending.receipt()
		if !exact || ack.Cursor != stream.Acked+1 || stream.OfferedFrameSHA != ack.FrameSHA {
			return nil, false, errSourceStockReorder
		}
		raw, err := json.Marshal(sourceCreationStreamStatus{sourceCreationStreamSchema, "receipt_required", ack.Cursor,
			ack.EventID, ack.EventSHA, ack.FrameSHA})
		return raw, true, err
	}
	if stream.Acked == stream.Tail {
		pdfDigest := ""
		if invoices && journal.lifecycle.stream.permitsInvoicePDFOffer(journal.state) {
			pdfDigest, err = journal.state.nextNativeInvoicePDF()
			if err != nil {
				return nil, false, err
			}
		}
		// Respect already-assigned product cursors. At idle rotate the
		// optional channels so a continuous stock/order stream cannot
		// starve a sealed PDF readiness event.
		if pdfDigest != "" && stream.LastReceipt != nil && journal.state.NativeOrderStream != nil &&
			journal.state.NativeOrderStream.Received[stream.LastReceipt.EventID].Cursor == stream.Acked {
			raw, err := journal.offerNativeInvoicePDF(pdfDigest)
			return raw, false, err
		}
		stockReady := reorder && journal.lifecycle.stream.trackStockReorder && stock != nil && len(stock.Queued) != 0
		afterStock := stock != nil && stock.LastAck != nil && stock.LastAck.Cursor == stream.Acked
		if stockReady && !afterStock {
			raw, err := journal.offerStockReorder()
			return raw, false, err
		}
		if orders && journal.lifecycle.stream.permitsNativePatrisOrderOffer(journal.state) {
			id, err := journal.state.nextNativePatrisOrder()
			if err != nil {
				return nil, false, err
			}
			if id != "" {
				raw, err := journal.offerNativePatrisOrder(id)
				return raw, false, err
			}
		}
		if pdfDigest != "" {
			raw, err := journal.offerNativeInvoicePDF(pdfDigest)
			return raw, false, err
		}
		if stockReady {
			raw, err := journal.offerStockReorder()
			return raw, false, err
		}
		return nil, false, nil
	}
	if pending := journal.state.TrackedPending; pending != nil && pending.Cursor == stream.Acked+1 {
		if !tracked {
			// A creation-only peer must never receive/advance an unknown
			// update frame. Keep the durable exact cursor for its owner.
			return nil, false, nil
		}
		id := pending.ack()
		if stream.OfferedFrameSHA != "" {
			raw, err := json.Marshal(sourceCreationStreamStatus{sourceCreationStreamSchema, "receipt_required", id.Cursor,
				id.EventID, id.EventSHA, id.FrameSHA})
			return raw, true, err
		}
		candidate := journal.state
		updated := *stream
		updated.OfferedFrameSHA = id.FrameSHA
		candidate.Stream = &updated
		if err := journal.persist(candidate); err != nil {
			return nil, false, err
		}
		return bytes.Clone(pending.Frame), false, nil
	}
	code, record := journal.state.streamRecord(stream.Acked + 1)
	if record == nil || record.Delivery == nil || record.Witness == nil {
		return nil, false, errSourceProductLifecycleScope
	}
	if stream.OfferedFrameSHA != "" {
		raw, err := json.Marshal(sourceCreationStreamStatus{sourceCreationStreamSchema, "receipt_required", record.StreamSequence,
			record.EventID, record.Delivery.EventSHA256, stream.OfferedFrameSHA})
		return raw, true, err
	}
	raw, err = sourceCreationFrameBytes(code, record)
	if err != nil {
		return nil, false, err
	}
	candidate := journal.state
	updated := *stream
	updated.OfferedFrameSHA = lifecycleHash(raw)
	candidate.Stream = &updated
	if err := journal.persist(candidate); err != nil {
		return nil, false, err
	}
	return raw, false, nil
}

var errSourceCreationStreamAck = errors.New("product_creation_stream_receipt_mismatch")

// Resume is a bounded read of the one reserved frame, not another delivery
// reservation or an effect. Only the authenticated subscriber that owns
// serialized broker intake may attest exact native absence; a lost/generic
// response is not that proof. Byte equality is enforced across upgrades.
func (outbox *sourceDeliveryOutbox) resumeCreationStreamFrame(proof sourceCreationStreamAck) ([]byte, error) {
	return outbox.resumeCreationStreamFrameForNegotiated(proof, false)
}

func (outbox *sourceDeliveryOutbox) resumeCreationStreamFrameForNegotiated(proof sourceCreationStreamAck, orders bool) ([]byte, error) {
	return outbox.resumeCreationStreamFrameWithInvoices(proof, orders, false)
}

func (outbox *sourceDeliveryOutbox) resumeCreationStreamFrameWithInvoices(proof sourceCreationStreamAck, orders, invoices bool) ([]byte, error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	journal, ok := outbox.creationStreamLocked()
	if !ok {
		return nil, errSourceProductLifecycleScope
	}
	stream := journal.state.Stream
	if proof.Type != "resume" || proof.AdmissionState != "absent" || stream.OfferedFrameSHA == "" || proof.Cursor != stream.Acked+1 {
		return nil, errSourceCreationStreamAck
	}
	if pending := journal.state.nativeInvoicePDFStreamPending(); pending != nil && pending.Cursor == proof.Cursor {
		ack, exact := pending.receipt(journal.state)
		ack.Type, ack.AdmissionState = "resume", "absent"
		if !invoices || !journal.lifecycle.stream.permitsInvoicePDFOffer(journal.state) ||
			!exact || proof != ack || stream.OfferedFrameSHA != ack.FrameSHA {
			return nil, errSourceCreationStreamAck
		}
		return bytes.Clone(pending.Frame), nil
	}
	if pending := journal.state.nativePatrisOrderStreamPending(); pending != nil && pending.Cursor == proof.Cursor {
		ack, exact := pending.receipt(journal.state.NativeOrders)
		ack.Type, ack.AdmissionState = "resume", "absent"
		if !orders || !journal.lifecycle.stream.permitsNativePatrisOrderOffer(journal.state) ||
			!exact || proof != ack || stream.OfferedFrameSHA != ack.FrameSHA {
			return nil, errSourceCreationStreamAck
		}
		return bytes.Clone(pending.Frame), nil
	}
	if stock := journal.state.StockReorder; stock != nil && stock.Pending != nil && stock.Pending.Cursor == proof.Cursor {
		ack, _, exact := stock.Pending.receipt()
		ack.Type, ack.AdmissionState = "resume", "absent"
		if !exact || proof != ack || stream.OfferedFrameSHA != ack.FrameSHA {
			return nil, errSourceCreationStreamAck
		}
		return bytes.Clone(stock.Pending.Frame), nil
	}
	if pending := journal.state.TrackedPending; pending != nil && pending.Cursor == proof.Cursor {
		ack := pending.ack()
		ack.Type, ack.AdmissionState = "resume", "absent"
		if proof != ack || stream.OfferedFrameSHA != ack.FrameSHA {
			return nil, errSourceCreationStreamAck
		}
		return bytes.Clone(pending.Frame), nil
	}
	code, record := journal.state.streamRecord(proof.Cursor)
	if !proof.matchesOffer(record, stream.OfferedFrameSHA) || record.Witness == nil {
		return nil, errSourceCreationStreamAck
	}
	raw, err := sourceCreationFrameBytes(code, record)
	if err != nil || !secureTokenEqual(lifecycleHash(raw), stream.OfferedFrameSHA) {
		return nil, errSourceCreationStreamAck
	}
	return raw, nil
}

func (outbox *sourceDeliveryOutbox) acknowledgeCreationStream(ack sourceCreationStreamAck) error {
	return outbox.acknowledgeCreationStreamForCapabilities(ack, false)
}

func (outbox *sourceDeliveryOutbox) acknowledgeCreationStreamForCapabilities(ack sourceCreationStreamAck, reorder bool) error {
	return outbox.acknowledgeCreationStreamForNegotiated(ack, reorder, false)
}

func (outbox *sourceDeliveryOutbox) acknowledgeCreationStreamForNegotiated(ack sourceCreationStreamAck, reorder, orders bool) error {
	return outbox.acknowledgeCreationStreamFrameWithInvoices(ack, reorder, orders, false)
}

func (outbox *sourceDeliveryOutbox) acknowledgeCreationStreamFrameWithInvoices(ack sourceCreationStreamAck, reorder, orders, invoices bool) error {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	journal, ok := outbox.creationStreamLocked()
	if !ok {
		return errSourceProductLifecycleScope
	}
	stream := journal.state.Stream
	if stream.OfferedFrameSHA == "" || ack.Cursor != stream.Acked+1 {
		return errSourceCreationStreamAck
	}
	candidate := journal.state
	stockAcked := false
	orderAcked := false
	pdfAcked := false
	if pending := candidate.nativeInvoicePDFStreamPending(); pending != nil && pending.Cursor == ack.Cursor {
		expected, exact := pending.receipt(candidate)
		if !exact || expected != ack || stream.OfferedFrameSHA != ack.FrameSHA {
			return errSourceCreationStreamAck
		}
		candidate = candidate.withNativeInvoicePDFAck(ack)
		pdfAcked = true
	} else if pending := candidate.nativePatrisOrderStreamPending(); pending != nil && pending.Cursor == ack.Cursor {
		expected, exact := pending.receipt(candidate.NativeOrders)
		if !exact || expected != ack || stream.OfferedFrameSHA != ack.FrameSHA {
			return errSourceCreationStreamAck
		}
		candidate = candidate.withNativePatrisOrderAck(ack)
		orderAcked = true
	} else if stock := candidate.StockReorder; stock != nil && stock.Pending != nil && stock.Pending.Cursor == ack.Cursor {
		expected, _, exact := stock.Pending.receipt()
		if !exact || expected != ack || stream.OfferedFrameSHA != ack.FrameSHA {
			return errSourceCreationStreamAck
		}
		next := *stock
		next.Queued = maps.Clone(next.Queued)
		delete(next.Queued, ack.EventID)
		next.AckCount++
		next.LastAck, next.Pending = &ack, nil
		candidate.StockReorder = &next
		stockAcked = true
	} else if pending := candidate.TrackedPending; pending != nil && pending.Cursor == ack.Cursor {
		if ack != pending.ack() || stream.OfferedFrameSHA != ack.FrameSHA {
			return errSourceCreationStreamAck
		}
		candidate = candidate.withTrackedProductAck(ack, journal.lifecycle.stream.trackWooEvidence)
	} else {
		_, record := candidate.streamRecord(ack.Cursor)
		if !ack.matches(record, stream.OfferedFrameSHA) {
			return errSourceCreationStreamAck
		}
	}
	updated := *stream
	updated.Acked, updated.OfferedFrameSHA, updated.LastReceipt = ack.Cursor, "", &ack
	candidate.Stream = &updated
	// Preserve the existing reorder/track rotation when orders are absent.
	// With all three ready, a reorder ACK can yield to an order, and an
	// order ACK gives the existing tracked-update lane its turn.
	stockReady := reorder && !stockAcked && !orderAcked && !pdfAcked && journal.lifecycle.stream.trackStockReorder &&
		candidate.StockReorder != nil && len(candidate.StockReorder.Queued) != 0 && updated.Acked == updated.Tail
	orderReady := false
	if orders && !stockReady && !orderAcked && !pdfAcked && updated.Acked == updated.Tail &&
		journal.lifecycle.stream.permitsNativePatrisOrderOffer(candidate) {
		id, err := candidate.nextNativePatrisOrder()
		if err != nil {
			return err
		}
		orderReady = id != ""
	}
	pdfReady := false
	if invoices && !stockReady && !orderReady && !pdfAcked && updated.Acked == updated.Tail &&
		journal.lifecycle.stream.permitsInvoicePDFOffer(candidate) {
		digest, err := candidate.nextNativeInvoicePDF()
		if err != nil {
			return err
		}
		pdfReady = digest != ""
	}
	if journal.lifecycle.stream.trackUpdates && !stockReady && !orderReady && !pdfReady {
		var err error
		candidate, err = reserveNextObservedTrackedRevision(candidate)
		if err != nil {
			return err
		}
	}
	if err := journal.persist(candidate); err != nil {
		return err
	}
	if journal.lifecycle.stream.stageTrackedWoo {
		outbox.signal() // applied catalog proof may already be waiting for this ACK
	}
	return nil
}
