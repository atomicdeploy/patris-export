package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"time"
	"unicode/utf8"
)

const (
	lifecycleEventSchema      = "digitalogic.lifecycle.event.v1"
	lifecycleAdmissionSchema  = "digitalogic.lifecycle.admission.v1"
	lifecycleAdmissionReceipt = "digitalogic.lifecycle.admission-receipt.v1"
	lifecycleStatusSchema     = "digitalogic.lifecycle.status.v1"
	lifecycleStatusReceipt    = "digitalogic.lifecycle.status-receipt.v1"
	lifecycleMaxEventBytes    = 16 << 10
	lifecycleMaxReceiptBytes  = 4096
	lifecycleMaxAdmissions    = 3
	lifecycleMaxStatusProbes  = 6
	lifecycleExchangeTimeout  = 5 * time.Second
)

// sourceLifecycleBinding owns the existing authenticated catalog/WordPress
// exchange and optional direct read of first-capture evidence. It does not
// own a broker URL or a provider destination.
type sourceLifecycleBinding struct {
	scope        string
	channels     []string
	exchange     func(context.Context, sourceLifecycleOperation, []byte) (sourceLifecycleReply, error)
	creationLink func(context.Context, sourceLifecycleOperation, []byte, sourceCreationLinkAdmission) (sourceLifecycleReply, error)
	native       *protectedCreationLinkRuntime
	stream       *sourceCreationStreamConfig
}

type sourceLifecycleOperation string

const (
	lifecycleAdmit  sourceLifecycleOperation = "admit"
	lifecycleStatus sourceLifecycleOperation = "status"
)

type sourceLifecycleReply struct {
	Status int
	Body   []byte
	// Only the protected adapter, after authenticating the exact route and
	// its absence semantics for this request, may supply this evidence. It
	// is not an HTTP body decoder and a generic 404 does not populate it.
	VerifiedAbsent *sourceLifecycleAbsence
}

type sourceLifecycleAbsence struct {
	Scope       string
	EventID     string
	EventSHA256 string
}

func (proof *sourceLifecycleAbsence) matches(scope string, record *sourceProductCreation) bool {
	return proof != nil && proof.Scope == scope && proof.EventID == record.EventID && proof.EventSHA256 == record.Delivery.EventSHA256
}

func (binding *sourceLifecycleBinding) valid() bool {
	hasLegacyExchange := (binding.exchange != nil) != (binding.creationLink != nil)
	hasNativeExchange := binding.native != nil && binding.exchange == nil && binding.creationLink == nil
	return (hasNativeExchange || (binding.native == nil && hasLegacyExchange)) && validLifecycleText(binding.scope) && validLifecycleChannels(binding.channels) &&
		(binding.stream == nil || (hasNativeExchange && creationStreamChannelsMatch(binding.channels, binding.stream.notifyTelegram)))
}

func (binding *sourceLifecycleBinding) journalSchema() string {
	if binding == nil {
		return sourceProductCreationsSchema
	}
	if binding.creationLink != nil || binding.native != nil {
		return sourceProductCreationLinkSchema
	}
	return sourceProductLifecycleSchema
}

func validLifecycleText(value string) bool {
	if !validDiscoveryKey(value) || !utf8.ValidString(value) {
		return false
	}
	for _, r := range value {
		if r < 32 || r == 127 {
			return false
		}
	}
	return true
}

func validLifecycleChannels(channels []string) bool {
	for i, channel := range channels {
		if (channel != "telegram" && channel != "bale" && channel != "ntfy") || slices.Contains(channels[:i], channel) {
			return false
		}
	}
	return true
}

type sourceLifecycleEvent struct {
	Schema        string `json:"schema"`
	EventID       string `json:"event_id"`
	EventType     string `json:"event_type"`
	Source        string `json:"source"`
	SourceContext struct {
		ID      string `json:"source_id"`
		Dataset string `json:"dataset"`
	} `json:"source_context"`
	OccurredAt string `json:"occurred_at"`
	Subject    struct {
		Kind        string  `json:"kind"`
		ProductID   *string `json:"product_id"`
		ProductCode string  `json:"product_code"`
	} `json:"subject"`
	Cause struct {
		Kind      string `json:"kind"`
		ReceiptID string `json:"receipt_id"`
	} `json:"cause"`
	Generation string `json:"generation"`
	Data       struct {
		SourceRevision    string  `json:"source_revision"`
		PublicURL         *string `json:"public_url"`
		CreationBasis     string  `json:"creation_basis"`
		CaptureSnapshotID string  `json:"capture_snapshot_id"`
	} `json:"data"`
	Channels []string `json:"notify_channels"`
}

func makeSourceLifecycleEvent(state sourceProductCreationsState, code string, record *sourceProductCreation, committedAt time.Time, channels []string) sourceLifecycleEvent {
	event := sourceLifecycleEvent{
		Schema: lifecycleEventSchema, EventID: record.EventID, EventType: "product.created", Source: "patris_export",
		OccurredAt: committedAt.UTC().Format(time.RFC3339Nano), Generation: record.SourceRevision, Channels: append([]string{}, channels...),
	}
	event.SourceContext.ID, event.SourceContext.Dataset = state.SourceID, state.Dataset
	event.Subject.Kind, event.Subject.ProductCode = "product", code
	event.Cause.Kind, event.Cause.ReceiptID = "genuine_create", "patris-creation:"+record.EventID
	event.Data.SourceRevision = record.SourceRevision
	event.Data.CreationBasis, event.Data.CaptureSnapshotID = "post_baseline_first_appearance", record.SnapshotEventID
	return event
}

type sourceLifecycleRecord struct {
	EventBytes   []byte    `json:"event_bytes"`
	EventSHA256  string    `json:"event_sha256"`
	State        string    `json:"state"`
	Admissions   int       `json:"admissions"`
	StatusProbes int       `json:"status_probes"`
	NextAt       time.Time `json:"next_at"`
	Notification string    `json:"notification_state,omitempty"`
}

func lifecycleHash(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func newSourceLifecycleRecord(state sourceProductCreationsState, code string, record *sourceProductCreation, at time.Time, channels []string) *sourceLifecycleRecord {
	body, _ := json.Marshal(makeSourceLifecycleEvent(state, code, record, at, channels))
	return &sourceLifecycleRecord{EventBytes: body, EventSHA256: lifecycleHash(body), State: "pending"}
}

func (entry *sourceLifecycleRecord) valid(state sourceProductCreationsState, code string, record *sourceProductCreation) bool {
	if entry == nil || entry.Admissions < 0 || entry.Admissions > lifecycleMaxAdmissions || entry.StatusProbes < 0 || entry.StatusProbes > lifecycleMaxStatusProbes ||
		!validLifecycleText(code) || !validLifecycleText(state.SourceID) || !validLifecycleText(state.Dataset) ||
		len(entry.EventBytes) == 0 || len(entry.EventBytes) > lifecycleMaxEventBytes || lifecycleHash(entry.EventBytes) != entry.EventSHA256 {
		return false
	}
	var event sourceLifecycleEvent
	dec := json.NewDecoder(bytes.NewReader(entry.EventBytes))
	dec.DisallowUnknownFields()
	if dec.Decode(&event) != nil || dec.Decode(new(any)) != io.EOF || !validLifecycleChannels(event.Channels) {
		return false
	}
	if state.Stream != nil && !creationStreamChannelsMatch(event.Channels, state.Stream.TelegramGranted) {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, event.OccurredAt)
	// Verify the persisted hash and projection, never regenerate the bytes
	// that were used to identify an admission to the broker.
	if err != nil || at.Unix() <= 0 || at.Before(record.ObservedAt) || !reflect.DeepEqual(event, makeSourceLifecycleEvent(state, code, record, at, event.Channels)) {
		return false
	}
	switch entry.State {
	case "pending":
		return entry.Notification == "" && entry.Admissions < lifecycleMaxAdmissions
	case "probing":
		return entry.Notification == "" && entry.Admissions > 0
	case "held":
		return entry.Notification == "" && entry.Admissions > 0 && entry.NextAt.IsZero()
	case "committed":
		return entry.Admissions > 0 && entry.NextAt.IsZero() && lifecycleNotificationValid(entry.Notification, len(event.Channels) != 0, lifecycleStatus)
	default:
		return false
	}
}

type sourceLifecycleRequest struct {
	Schema      string `json:"schema"`
	EventID     string `json:"event_id"`
	EventSHA256 string `json:"event_sha256"`
	// encoding/json encodes []byte as standard base64, preserving every byte.
	EventBytes []byte `json:"event_base64,omitempty"`
}

func lifecycleRequestValue(record *sourceProductCreation, operation sourceLifecycleOperation) sourceLifecycleRequest {
	request := sourceLifecycleRequest{Schema: lifecycleStatusSchema, EventID: record.EventID, EventSHA256: record.Delivery.EventSHA256}
	if operation == lifecycleAdmit {
		request.Schema, request.EventBytes = lifecycleAdmissionSchema, record.Delivery.EventBytes
	}
	return request
}

func lifecycleRequest(record *sourceProductCreation, operation sourceLifecycleOperation) []byte {
	encoded, _ := json.Marshal(lifecycleRequestValue(record, operation))
	return encoded
}

// The closed per-row item in the existing creation_link_v1 carrier. The
// configured private adapter still owns selection and durable binding of the
// actual first transmitted catalog body/coverage plus the typed Woo receipt.
// This item alone proves neither receipt nor admission to the broker.
type sourceCreationLinkItem struct {
	Event       sourceLifecycleRequest    `json:"event"`
	Capture     sourceCreationLinkCapture `json:"capture"`
	ProductCode string                    `json:"product_code"`
	RecordHash  string                    `json:"record_hash"`
}

type sourceCreationLinkCapture struct {
	SnapshotID     string `json:"snapshot_id"`
	SourceRevision string `json:"source_revision"`
	GeneratedAt    string `json:"generated_at"`
}

// Every V4 issuer call has both the immutable event/capture item and the
// independently retained local witness for its first catalog reservation.
// It does not choose an issuer or supply credentials to a remote caller.
type sourceCreationLinkAdmission struct {
	Item    sourceCreationLinkItem
	Witness sourceCreationLinkWitness
	Product *sourceCreationPublicFacts
}

func sourceCreationLinkForRecord(code string, record *sourceProductCreation) sourceCreationLinkItem {
	item := sourceCreationLinkItem{
		Event:       lifecycleRequestValue(record, lifecycleAdmit),
		ProductCode: code, RecordHash: record.Witness.RecordHash,
	}
	item.Event.EventBytes = bytes.Clone(item.Event.EventBytes)
	item.Capture.SnapshotID = record.SnapshotEventID
	item.Capture.SourceRevision = record.SourceRevision
	item.Capture.GeneratedAt = record.Witness.GeneratedAt
	return item
}

func lifecycleNotificationValid(notification string, hasChannels bool, operation sourceLifecycleOperation) bool {
	if !hasChannels {
		return notification == "not_required"
	}
	switch notification {
	case "pending", "blocked":
		return true
	case "delivering", "partial", "delivered", "uncertain", "failed":
		return operation == lifecycleStatus
	default:
		return false
	}
}

// Check the closed flat receipt, rejecting duplicate fields as well as unknown
// or missing names before any identity is considered confirmed.
func lifecycleReceiptFields(body []byte) map[string]json.RawMessage {
	if len(body) == 0 || len(body) > lifecycleMaxReceiptBytes || !utf8.Valid(body) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if err != nil || !ok || fields[key] != nil {
			return nil
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil
		}
		fields[key] = value
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') || dec.Decode(new(any)) != io.EOF {
		return nil
	}
	return fields
}

func verifyLifecycleReceipt(record *sourceProductCreation, operation sourceLifecycleOperation, reply sourceLifecycleReply) (string, bool) {
	wantStatus, wantSchema, wantFields := http.StatusOK, lifecycleStatusReceipt, 6
	if operation == lifecycleAdmit {
		wantStatus, wantSchema, wantFields = http.StatusAccepted, lifecycleAdmissionReceipt, 7
	}
	if reply.Status != wantStatus {
		return "", false
	}
	fields := lifecycleReceiptFields(reply.Body)
	if len(fields) != wantFields {
		return "", false
	}
	stringField := func(key string) string {
		var value string
		_ = json.Unmarshal(fields[key], &value)
		return value
	}
	if stringField("schema") != wantSchema || !bytes.Equal(fields["ok"], []byte("true")) ||
		stringField("event_id") != record.EventID || stringField("event_sha256") != record.Delivery.EventSHA256 || stringField("admission_state") != "committed" {
		return "", false
	}
	if operation == lifecycleAdmit && stringField("disposition") != "admitted" && stringField("disposition") != "duplicate" {
		return "", false
	}
	var event sourceLifecycleEvent
	if json.Unmarshal(record.Delivery.EventBytes, &event) != nil {
		return "", false
	}
	notification := stringField("notification_state")
	return notification, lifecycleNotificationValid(notification, len(event.Channels) != 0, operation)
}

// runProductLifecycle is scheduled only for an explicitly provided protected
// transport. It recovers from journal state before waiting for a wake and never
// delays catalog delivery while awaiting an admission or status exchange.
func (outbox *sourceDeliveryOutbox) runProductLifecycle(ctx context.Context) {
	for ctx.Err() == nil {
		worked, err := outbox.processProductLifecycleOnce(ctx)
		if worked && err == nil {
			continue
		}
		delay, pending := outbox.productLifecycleNextCheck()
		if err != nil {
			// A failed journal write is not a replay permit. Wait before
			// retrying the persistent state transition, not the network effect.
			delay, pending = outbox.retryDelay(1), true
		}
		var timer *time.Timer
		var retry <-chan time.Time
		if pending {
			timer = time.NewTimer(max(delay, time.Millisecond))
			retry = timer.C
		}
		select {
		case <-ctx.Done():
		case <-outbox.lifecycleWake:
		case <-retry:
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

func (outbox *sourceDeliveryOutbox) productLifecycleNextCheck() (time.Duration, bool) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if outbox.productCreations == nil || outbox.productCreations.lifecycle == nil {
		return 0, false
	}
	var soonest time.Time
	pending := false
	destination := outbox.lifecycleWorkDestination()
	for _, record := range outbox.productCreations.state.Seen {
		if !outbox.productCreations.lifecycleWorkReady(record, destination) {
			continue
		}
		if !pending || record.Delivery.NextAt.Before(soonest) {
			soonest, pending = record.Delivery.NextAt, true
		}
	}
	return soonest.Sub(outbox.now()), pending
}

func productLifecycleWorkPending(record *sourceProductCreation) bool {
	return record != nil && record.Delivery != nil && (record.Delivery.State == "pending" || record.Delivery.State == "probing")
}

func (outbox *sourceDeliveryOutbox) lifecycleWorkDestination() string {
	if outbox.productCreations.lifecycle.creationLink == nil {
		return ""
	}
	cfg := outbox.server.Config()
	if !cfg.SendUpdates.CaptureProductCreations {
		return ""
	}
	return sourceDeliveryDestinationKey(cfg)
}

func (j *sourceProductCreations) lifecycleWorkReady(record *sourceProductCreation, destination string) bool {
	if !productLifecycleWorkPending(record) {
		return false
	}
	if j.lifecycle.creationLink != nil {
		return destination != "" && record.CatalogAnchor != "" && record.Witness != nil && record.Witness.PublicFactsJSON != "" &&
			j.state.CatalogAnchors[record.CatalogAnchor].DestinationKey == destination
	}
	return true
}

// The durable reservation and receipt state belong to the existing journal;
// viewer frames, WebSocket reconnects and wake delivery cannot advance them.
func (outbox *sourceDeliveryOutbox) processProductLifecycleOnce(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	outbox.mu.Lock()
	journal := outbox.productCreations
	if journal == nil || journal.lifecycle == nil || outbox.lifecycleInFlight {
		outbox.mu.Unlock()
		return false, nil
	}
	now := outbox.now().UTC()
	destination := outbox.lifecycleWorkDestination()
	var code string
	for key, record := range journal.state.Seen {
		if !journal.lifecycleWorkReady(record, destination) || record.Delivery.NextAt.After(now) {
			continue
		}
		if code == "" || key < code {
			code = key
		}
	}
	if code == "" {
		outbox.mu.Unlock()
		return false, nil
	}
	record := *journal.state.Seen[code]
	var linked sourceCreationLinkAdmission
	if journal.lifecycle.creationLink != nil {
		witness, ok := journal.creationLinkWitness(journal.lifecycle.scope, journal.state.SourceID, journal.state.Dataset, code, record.EventID, destination)
		facts, validFacts := decodeSourceCreationPublicFacts(record.Witness.PublicFactsJSON)
		if !ok || !validFacts {
			outbox.mu.Unlock()
			return false, errSourceProductLifecycleScope
		}
		linked = sourceCreationLinkAdmission{
			Item: sourceCreationLinkForRecord(code, &record), Witness: witness,
			Product: facts,
		}
	}
	delivery := *record.Delivery
	record.Delivery = &delivery
	operation := lifecycleStatus
	if delivery.State == "pending" {
		operation = lifecycleAdmit
		delivery.State, delivery.Admissions = "probing", delivery.Admissions+1
	} else if delivery.StatusProbes == lifecycleMaxStatusProbes {
		delivery.State, delivery.NextAt = "held", time.Time{}
		err := journal.replaceLifecycleRecord(code, &record)
		outbox.mu.Unlock()
		return err == nil, err
	} else {
		delivery.StatusProbes++
	}
	// An interrupted reservation resumes with status, never another blind POST.
	delivery.NextAt = time.Time{}
	if err := journal.replaceLifecycleRecord(code, &record); err != nil {
		outbox.mu.Unlock()
		return false, err
	}
	outbox.lifecycleInFlight = true
	outbox.mu.Unlock()

	bounded, cancel := context.WithTimeout(ctx, lifecycleExchangeTimeout)
	request := lifecycleRequest(&record, operation)
	var reply sourceLifecycleReply
	var exchangeErr error
	if journal.lifecycle.creationLink != nil {
		reply, exchangeErr = journal.lifecycle.creationLink(bounded, operation, request, linked)
	} else {
		reply, exchangeErr = journal.lifecycle.exchange(bounded, operation, request)
	}
	cancel()

	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	defer func() { outbox.lifecycleInFlight = false }()
	// The reserved copy is already in journal.state. Never mutate it in place:
	// on a receipt write failure the next run must still probe.
	result := delivery
	if notification, ok := verifyLifecycleReceipt(&record, operation, reply); exchangeErr == nil && ok {
		result.State, result.Notification = "committed", notification
	} else if exchangeErr == nil && reply.Status == http.StatusConflict {
		result.State = "held"
	} else if operation == lifecycleStatus && exchangeErr == nil && reply.Status == http.StatusNotFound && reply.VerifiedAbsent.matches(journal.lifecycle.scope, &record) {
		result.State = "held"
		if journal.lifecycle.creationLink == nil && result.Admissions < lifecycleMaxAdmissions && result.StatusProbes < lifecycleMaxStatusProbes {
			result.State = "pending"
		}
	} else if result.StatusProbes >= lifecycleMaxStatusProbes {
		result.State = "held"
	}
	if result.State == "pending" || result.State == "probing" {
		result.NextAt = outbox.now().UTC().Add(outbox.retryDelay(result.Admissions + result.StatusProbes))
	}
	record.Delivery = &result
	return true, journal.replaceLifecycleRecord(code, &record)
}

func (journal *sourceProductCreations) replaceLifecycleRecord(code string, record *sourceProductCreation) error {
	candidate := journal.state
	candidate.Seen = maps.Clone(candidate.Seen)
	candidate.Seen[code] = record
	return journal.persist(candidate)
}
