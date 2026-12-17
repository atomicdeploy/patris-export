package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const (
	sourceDeliveryOutboxSchema   = "patris.source-delivery-outbox/v1"
	sourceDeliveryOutboxMaxBytes = 36 << 20
	sourceDeliveryRetryMaximum   = 5 * time.Minute
)

var errSourceDeliveryOutbox = errors.New("source_delivery_outbox_unavailable")

type sourceDeliveryOutboxEntry struct {
	Event               updateout.Event                 `json:"event"`
	TransmittedContract *sourceDeliveryContractIdentity `json:"transmitted_contract,omitempty"`
	// SourceObservedAt is intentionally process-local. Persisting an additive
	// field would make rollback binaries (which decode v1 with unknown-field
	// rejection) unable to open a pending outbox. After restart diagnostics fall
	// back to PreparedAt while delivery identity remains unchanged.
	SourceObservedAt time.Time `json:"-"`
	PreparedAt       time.Time `json:"prepared_at"`
	QueuedAt         time.Time `json:"queued_at"`
	Attempts         int       `json:"attempts"`
	ProbeAttempts    int       `json:"probe_attempts,omitempty"`
	State            string    `json:"state"`
	FailureCode      string    `json:"failure_code,omitempty"`
	OutcomeUnknown   bool      `json:"outcome_unknown,omitempty"`
	// Nonempty only for an enrolled creation-link input. An older reader
	// must not treat a sealed write as a legacy replayable catalog request.
	ProtectedCreationLink bool                        `json:"protected_creation_link,omitempty"`
	ProtectedNextProbeAt  *time.Time                  `json:"protected_next_probe_at,omitempty"`
	CreationContinuation  *sourceCreationContinuation `json:"creation_continuation,omitempty"`
}

type sourceDeliveryContractIdentity struct {
	EventID     string           `json:"event_id"`
	Source      canonical.Source `json:"source"`
	GeneratedAt string           `json:"generated_at"`
}

type sourceDeliveryOutboxState struct {
	Schema         string                     `json:"schema"`
	DestinationKey string                     `json:"destination_key,omitempty"`
	Active         *sourceDeliveryOutboxEntry `json:"active,omitempty"`
	Latest         *sourceDeliveryOutboxEntry `json:"latest,omitempty"`
}

type sourceDeliveryOutbox struct {
	coordinator *coordinatorProducer
	mu          sync.Mutex
	server      *Server
	path        string
	state       sourceDeliveryOutboxState
	// deliveredDestinationKey is process-local on purpose. After a restart an
	// empty outbox cannot prove which receiver baseline exists, so the first
	// observed update is safely promoted to a full snapshot again.
	deliveredDestinationKey    string
	wake                       chan struct{}
	now                        func() time.Time
	retryBase                  time.Duration
	deliver                    func(appconfig.Config, updateout.Event, time.Time, time.Time) (updateout.DeliveryResult, string, error)
	probe                      func(context.Context, appconfig.Config, *canonical.Envelope) (sourceDeliveryReceiptProbe, error)
	productCreations           *sourceProductCreations
	lifecycleWake              chan struct{}
	lifecycleInFlight          bool
	protectedInFlight          bool
	streamWake                 chan struct{}
	streamConnected            bool
	streamCloseHistory         sourceCreationStreamCloseHistory
	stockReorderUnavailable    bool
	nativeOrderWatchState      string
	nativeInvoicePDFWatchState string
}

func newSourceDeliveryOutbox(server *Server, path string) (*sourceDeliveryOutbox, error) {
	if server != nil {
		cfg := server.Config()
		if creationLinkEnabled(cfg.SendUpdates) {
			runtime, err := newProtectedCreationLinkRuntime(server, cfg)
			if err != nil {
				return nil, err
			}
			stream, err := protectedCreationStreamConfig(cfg)
			if err != nil {
				return nil, err
			}
			binding := &sourceLifecycleBinding{scope: runtime.scope, native: runtime, stream: stream}
			if stream != nil && stream.notifyTelegram {
				binding.channels = []string{"telegram"}
			}
			return newSourceDeliveryOutboxWithLifecycle(server, path, binding)
		}
		if lifecycleStreamEnabled(cfg.SendUpdates) || lifecycleStreamTelegramRequested(cfg.SendUpdates) ||
			(cfg.SendUpdates.LifecycleStream != nil && (cfg.SendUpdates.LifecycleStream.TrackWooEvidence || cfg.SendUpdates.LifecycleStream.StageTrackedWoo ||
				cfg.SendUpdates.LifecycleStream.TrackStockReorder || cfg.SendUpdates.LifecycleStream.StreamNativeOrders ||
				cfg.SendUpdates.LifecycleStream.NativeInvoicePDFDirectory != "" || cfg.SendUpdates.LifecycleStream.NativeInvoicePDFScopeSHA != "" ||
				cfg.SendUpdates.LifecycleStream.StreamNativeInvoicePDFs)) {
			return nil, errSourceProductLifecycleScope
		}
	}
	return newSourceDeliveryOutboxWithLifecycle(server, path, nil)
}

// Non-enrolled installations use the same catalog outbox without a binding.
func newSourceDeliveryOutboxWithLifecycle(server *Server, path string, binding *sourceLifecycleBinding) (*sourceDeliveryOutbox, error) {
	path = strings.TrimSpace(path)
	if server == nil || path == "" {
		return nil, errSourceDeliveryOutbox
	}
	outbox := &sourceDeliveryOutbox{
		server:    server,
		path:      path,
		state:     sourceDeliveryOutboxState{Schema: sourceDeliveryOutboxSchema},
		wake:      make(chan struct{}, 1),
		now:       time.Now,
		retryBase: time.Second,
		deliver:   server.dispatchUpdateEventNow,
		probe:     probeSourceDeliveryReceipt,
	}
	var coordinatorErr error
	outbox.coordinator, coordinatorErr = makeCoordinatorProducer(server.Config(), path+".coordinator-producer-v2.json")
	if coordinatorErr != nil {
		return nil, coordinatorErr
	}
	if err := outbox.load(); err != nil {
		if outbox.coordinator == nil {
			return nil, err
		}
		outbox.state = sourceDeliveryOutboxState{Schema: sourceDeliveryOutboxSchema}
		log.Print("Legacy destination journal unavailable; coordinator producer stays isolated")
	}
	if outbox.coordinator == nil && outbox.state.Active != nil && outbox.state.Active.ProtectedCreationLink && (binding == nil || binding.native == nil) {
		return nil, errSourceProductLifecycleScope
	}
	if outbox.coordinator == nil && binding != nil && binding.native != nil && outbox.state.Active != nil && outbox.state.DestinationKey != binding.native.destination {
		return nil, errSourceProductLifecycleScope
	}
	cfg := server.Config()
	if binding != nil && !cfg.SendUpdates.CaptureProductCreations {
		return nil, errSourceProductLifecycleScope
	}
	if cfg.SendUpdates.CaptureProductCreations {
		var err error
		outbox.productCreations, err = openSourceProductCreationsWithLifecycle(path+".product-creations.json", binding)
		if err != nil {
			return nil, err
		}
		if binding != nil && binding.native == nil {
			outbox.lifecycleWake = make(chan struct{}, 1)
		}
		if binding != nil && binding.stream != nil {
			outbox.streamWake = make(chan struct{}, 1)
		}
	}
	if err := outbox.migrateTransmittedContractsIfLegacy(cfg); err != nil {
		return nil, err
	}
	return outbox, nil
}

func canonicalSourceDeliveryEvent(event updateout.Event) bool {
	return event.SnapshotContract != nil && event.SnapshotContract.Schema == canonical.ContractName
}

func (outbox *sourceDeliveryOutbox) enqueue(cfg appconfig.Config, event updateout.Event, preparedAt, queuedAt time.Time) error {
	return outbox.enqueueWithObservation(cfg, event, preparedAt, queuedAt, false)
}

func (outbox *sourceDeliveryOutbox) enqueueWithObservation(cfg appconfig.Config, event updateout.Event, preparedAt, queuedAt time.Time, filesystemObservation bool) error {
	key := sourceDeliveryDestinationKey(cfg)
	if key == "" {
		return errSourceDeliveryOutbox
	}
	transmitted := sourceDeliveryTransmittedContract(cfg.SendUpdates, event)
	entry, err := sourceDeliveryOutboxEntryForEvent(event, transmitted, preparedAt, queuedAt)
	if err != nil {
		return err
	}

	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if creationLinkEnabled(cfg.SendUpdates) && !filesystemObservation {
		return errSourceProductLifecycleScope
	}
	if outbox.state.Active != nil && outbox.state.Active.ProtectedCreationLink && outbox.state.DestinationKey != key {
		return errSourceProductLifecycleScope
	}
	if filesystemObservation && cfg.SendUpdates.CaptureProductCreations {
		// Both observations share the existing source lane, but only the catalog
		// slot may coalesce. A retry after successful creation persistence is
		// safe even if writing the catalog outbox subsequently fails.
		if err := outbox.captureProductObservationLocked(cfg, event.SnapshotContract, event.Contract.DeletedCodes, entry.SourceObservedAt, entry.QueuedAt); err != nil {
			return err
		}
	}
	if filesystemObservation && event.Type == "initial" && outbox.productCreations != nil && outbox.productCreations.lifecycle != nil &&
		outbox.productCreations.lifecycle.native != nil && outbox.productCreations.lifecycle.native.matchesBaseline(event.SnapshotContract) {
		// The publisher enrolled precisely this complete original baseline.
		// The same initial observation seeds locally but is not a new push.
		outbox.deliveredDestinationKey = key
		return nil
	}
	if event.Type != "initial" && outbox.deliveredDestinationKey != key &&
		(outbox.state.Active == nil || outbox.state.DestinationKey != key) {
		// A configuration change can race a previously reserved filesystem
		// callback. Never let that callback establish a new receiver with a
		// delta: the snapshot is already attached to the event and is the only
		// safe first baseline for this destination.
		entry, err = sourceDeliverySnapshotFallback(event, preparedAt, queuedAt)
		if err != nil {
			return err
		}
	}
	if outbox.state.Active == nil || outbox.state.DestinationKey != key {
		outbox.state = sourceDeliveryOutboxState{
			Schema:         sourceDeliveryOutboxSchema,
			DestinationKey: key,
			Active:         entry,
		}
	} else if sourceDeliveryEntryID(outbox.state.Active) == sourceDeliveryEntryID(entry) {
		// A prior atomic write may have failed after the candidate was retained
		// in memory. Re-persist the same identity before acknowledging a watcher
		// retry; returning nil here would advance its baseline without durable
		// capture.
		if err := outbox.persistLocked(); err != nil {
			outbox.signal()
			return err
		}
		outbox.signal()
		return nil
	} else {
		if outbox.state.Latest != nil {
			previousObservedAt := outbox.state.Latest.SourceObservedAt
			if previousObservedAt.IsZero() || previousObservedAt.After(outbox.state.Latest.PreparedAt) {
				previousObservedAt = outbox.state.Latest.PreparedAt
			}
			event.SourceObservedAt = earlierSourceObservation(event.SourceObservedAt, previousObservedAt)
		}
		latest, latestErr := sourceDeliverySnapshotFallback(event, preparedAt, queuedAt)
		if latestErr != nil {
			return latestErr
		}
		outbox.state.Latest = latest
	}
	if err := outbox.persistLocked(); err != nil {
		// Retain the candidate in memory and wake the worker. The caller also
		// receives the error and therefore must not advance its watcher baseline.
		// If storage recovers without another source notification, the worker can
		// still durably persist and deliver this exact event.
		outbox.signal()
		return err
	}
	outbox.signal()
	return nil
}

// Capture a genuine watcher observation whose catalog revision has already
// been seen by a manual reader. The private V4 binding must also get an active
// or latest catalog input for a new Code even when the viewer delta is empty.
func (outbox *sourceDeliveryOutbox) captureUnchangedProductObservation(cfg appconfig.Config, snapshot *canonical.Envelope, observedAt, queuedAt time.Time) error {
	if outbox == nil || !cfg.SendUpdates.CaptureProductCreations || sourceDeliveryDestinationKey(cfg) == "" {
		return errSourceProductCreations
	}
	if err := validateSourceDeliveryContracts(snapshot, snapshot); err != nil {
		return err
	}
	outbox.mu.Lock()
	if outbox.needsNativeCreationCatalogLocked(snapshot) {
		outbox.mu.Unlock()
		event := updateout.Event{Type: "initial", Timestamp: queuedAt.UTC().Format(time.RFC3339Nano), SourceObservedAt: observedAt,
			Source: snapshot.Source.Dataset, KeyField: "Code", Contract: snapshot, SnapshotContract: snapshot}
		return outbox.enqueueWithObservation(cfg, event, queuedAt, queuedAt, true)
	}
	defer outbox.mu.Unlock()
	return outbox.captureProductObservationLocked(cfg, snapshot, nil, observedAt, queuedAt)
}

func (outbox *sourceDeliveryOutbox) needsNativeCreationCatalogLocked(snapshot *canonical.Envelope) bool {
	j := outbox.productCreations
	if j == nil || j.lifecycle == nil || j.lifecycle.native == nil || j.state.Seen == nil {
		return false
	}
	covered := make(map[string]bool)
	for _, entry := range []*sourceDeliveryOutboxEntry{outbox.state.Active, outbox.state.Latest} {
		if pending := sourceDeliveryEntryContract(entry); pending != nil {
			for _, row := range pending.Products {
				covered[row.ProductCode] = true
			}
		}
	}
	for _, row := range snapshot.Products {
		seen, known := j.state.Seen[row.ProductCode]
		// Unseen must get a real observation enqueue even if some older state
		// had that Code. A captured obligation needs an input only if no slot
		// already carries it.
		if !known || (seen != nil && !seen.NativeWitness.catalogCommitted() && !covered[row.ProductCode]) {
			return true
		}
	}
	return false
}

func (outbox *sourceDeliveryOutbox) captureProductObservationLocked(cfg appconfig.Config, snapshot *canonical.Envelope, deleted []canonical.Tombstone, observedAt, queuedAt time.Time) error {
	if outbox.productCreations == nil || snapshot.Source.ID != cfg.Canonical.SourceID {
		return errSourceProductCreations
	}
	journal := outbox.productCreations
	var initialHead *sourceNativeCatalogHead
	if journal.lifecycle != nil && journal.lifecycle.native != nil && journal.state.Seen == nil {
		var err error
		if initialHead, err = journal.lifecycle.native.initialCatalogHead(snapshot); err != nil {
			// The watcher cannot silently seed against an out-of-date or
			// repriced receiver copy and thereby hide a genuine new product.
			return errSourceProductLifecycleScope
		}
	}
	before := journal.captured
	if err := journal.observeWithNativeHead(snapshot, deleted, observedAt, queuedAt, initialHead); err != nil {
		return err
	}
	if journal.captured > before {
		outbox.signalProductLifecycle()
		outbox.signalCreationStream()
	}
	return nil
}

func (outbox *sourceDeliveryOutbox) signalProductLifecycle() {
	// The signal carries no business data and can safely coalesce. All work
	// is rediscovered and authorized from the exact durable journal record.
	select {
	case outbox.lifecycleWake <- struct{}{}:
	default:
	}
}

func sourceDeliveryOutboxEntryForEvent(event updateout.Event, transmitted *canonical.Envelope, preparedAt, queuedAt time.Time) (*sourceDeliveryOutboxEntry, error) {
	if event.Type != "initial" && event.Type != "update" {
		return nil, errSourceDeliveryOutbox
	}
	if event.Contract == nil || event.SnapshotContract == nil {
		return nil, errSourceDeliveryOutbox
	}
	if err := validateSourceDeliveryContracts(event.Contract, event.SnapshotContract); err != nil {
		return nil, err
	}
	if !sourceDeliveryContractBelongsToEvent(transmitted, event) {
		return nil, errSourceDeliveryOutbox
	}
	event.Raw = false
	event.Records = nil
	event.Changes = nil
	if event.Timestamp == "" {
		event.Timestamp = queuedAt.UTC().Format(time.RFC3339Nano)
	}
	observedAt := event.SourceObservedAt
	if observedAt.IsZero() || observedAt.After(preparedAt) {
		observedAt = preparedAt
	}
	return &sourceDeliveryOutboxEntry{
		Event: event,
		TransmittedContract: &sourceDeliveryContractIdentity{
			EventID:     transmitted.EventID,
			Source:      transmitted.Source,
			GeneratedAt: transmitted.GeneratedAt,
		},
		SourceObservedAt: observedAt.UTC(),
		PreparedAt:       preparedAt.UTC(),
		QueuedAt:         queuedAt.UTC(),
		State:            "pending",
	}, nil
}

func sourceDeliverySnapshotFallback(event updateout.Event, preparedAt, queuedAt time.Time) (*sourceDeliveryOutboxEntry, error) {
	snapshot := event.SnapshotContract
	fallback := updateout.Event{
		Type:             "initial",
		Timestamp:        event.Timestamp,
		SourceObservedAt: event.SourceObservedAt,
		Source:           event.Source,
		KeyField:         event.KeyField,
		Contract:         snapshot,
		SnapshotContract: snapshot,
	}
	return sourceDeliveryOutboxEntryForEvent(fallback, snapshot, preparedAt, queuedAt)
}

func earlierSourceObservation(current, candidate time.Time) time.Time {
	if current.IsZero() || (!candidate.IsZero() && candidate.Before(current)) {
		return candidate
	}
	return current
}

func sourceDeliveryTransmittedContract(delivery updateout.Config, event updateout.Event) *canonical.Envelope {
	if (updateout.Normalize(delivery).Mode == "full" || event.Type == "initial") && event.SnapshotContract != nil {
		return event.SnapshotContract
	}
	return event.Contract
}

func sourceDeliveryContractBelongsToEvent(contract *canonical.Envelope, event updateout.Event) bool {
	if contract == nil || contract.EventID == "" {
		return false
	}
	for _, candidate := range []*canonical.Envelope{event.Contract, event.SnapshotContract} {
		if candidate != nil && candidate.EventID == contract.EventID && candidate.Source.SameIdentity(contract.Source) && candidate.GeneratedAt == contract.GeneratedAt {
			return true
		}
	}
	return false
}

func sourceDeliveryEntryContract(entry *sourceDeliveryOutboxEntry) *canonical.Envelope {
	if entry == nil || entry.TransmittedContract == nil {
		return nil
	}
	identity := entry.TransmittedContract
	for _, candidate := range []*canonical.Envelope{entry.Event.Contract, entry.Event.SnapshotContract} {
		if candidate != nil && candidate.EventID == identity.EventID && candidate.Source.SameIdentity(identity.Source) && candidate.GeneratedAt == identity.GeneratedAt {
			return candidate
		}
	}
	return nil
}

func validateSourceDeliveryContracts(selected, snapshot *canonical.Envelope) error {
	if selected == nil || snapshot == nil || selected.Schema != canonical.ContractName || snapshot.Schema != canonical.ContractName {
		return errSourceDeliveryOutbox
	}
	encoded, err := json.Marshal(snapshot)
	if err != nil || len(encoded) > canonical.MaxSnapshotBytes {
		return errSourceDeliveryOutbox
	}
	verified, _, err := canonical.VerifySnapshotJSON(encoded)
	if err != nil || !verified.Source.SameIdentity(snapshot.Source) || verified.EventID != snapshot.EventID {
		return errSourceDeliveryOutbox
	}
	if selected.EventID == "" || !selected.Source.SameIdentity(snapshot.Source) {
		return errSourceDeliveryOutbox
	}
	if selected.EventType != "snapshot" && selected.EventType != "update" {
		return errSourceDeliveryOutbox
	}
	return nil
}

func sourceDeliveryDestinationKey(cfg appconfig.Config) string {
	delivery := updateout.Normalize(cfg.SendUpdates)
	if !sourceDeliveryOutboxConfigured(delivery) {
		return ""
	}
	fields := []any{
		delivery.URL,
		delivery.Method,
		delivery.Format,
		delivery.Mode,
		delivery.ProductSyncSecretEnv,
		delivery.Headers,
		cfg.Canonical,
	}
	if creationLinkEnabled(delivery) {
		fields = append(fields, delivery.CreationLink)
	}
	material, err := json.Marshal(fields)
	if err != nil {
		return ""
	}
	digest := sha256.Sum256(material)
	return hex.EncodeToString(digest[:])
}

// sourceDeliveryOutboxConfigured selects only the authenticated HTTP JSON
// receiver that exposes the authoritative companion receipt route. Generic
// REST webhooks, contract-only endpoints, and command delivery retain the
// established non-outbox dispatch path.
func sourceDeliveryOutboxConfigured(delivery updateout.Config) bool {
	delivery = updateout.Normalize(delivery)
	if !delivery.Enabled || delivery.URL == "" || delivery.Method != "POST" || delivery.Format != "json" ||
		!portableEnvironmentReference(delivery.ProductSyncSecretEnv) || len(delivery.Command) != 0 {
		return false
	}
	_, err := sourceDeliveryReceiptProbeURL(delivery.URL)
	return err == nil
}

func portableEnvironmentReference(value string) bool {
	value = strings.TrimSpace(value)
	for index, char := range value {
		if (char >= 'A' && char <= 'Z') || (char >= 'a' && char <= 'z') || char == '_' ||
			(index > 0 && char >= '0' && char <= '9') {
			continue
		}
		return false
	}
	return value != ""
}

func sourceDeliveryEntryID(entry *sourceDeliveryOutboxEntry) string {
	contract := sourceDeliveryEntryContract(entry)
	if contract == nil {
		return ""
	}
	return contract.EventID
}

func (outbox *sourceDeliveryOutbox) start(ctx context.Context, group *sync.WaitGroup) {
	if outbox == nil || group == nil {
		return
	}
	group.Add(1)
	go func() {
		defer group.Done()
		if outbox.coordinator != nil {
			outbox.coordinator.run(ctx)
		} else {
			outbox.run(ctx)
		}
	}()
	if outbox.lifecycleWake != nil {
		group.Add(1)
		go func() {
			defer group.Done()
			outbox.runProductLifecycle(ctx)
		}()
	}
	outbox.mu.Lock()
	pending := outbox.state.Active != nil || stageTrackedWooOn(outbox.productCreations)
	outbox.mu.Unlock()
	if pending {
		outbox.signal()
	}
}

func (outbox *sourceDeliveryOutbox) run(ctx context.Context) {
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-outbox.wake:
		case <-retry:
		}
		retry = nil
		for {
			pending, delay := outbox.processOnce()
			if !pending && delay == 0 {
				pending, delay = outbox.processTrackedWooOnce(ctx)
			}
			if !pending {
				break
			}
			if delay > 0 {
				timer := time.NewTimer(delay)
				retry = timer.C
				break
			}
		}
	}
}

func (outbox *sourceDeliveryOutbox) processOnce() (bool, time.Duration) {
	outbox.mu.Lock()
	if outbox.state.Active == nil {
		outbox.mu.Unlock()
		return false, 0
	}
	cfg := outbox.server.Config()
	if sourceDeliveryDestinationKey(cfg) != outbox.state.DestinationKey {
		outbox.state.Active.State = "configuration_changed"
		outbox.state.Active.FailureCode = "configuration_changed"
		_ = outbox.persistLocked()
		outbox.mu.Unlock()
		return true, sourceDeliveryRetryMaximum
	}
	if journal := outbox.productCreations; journal != nil && journal.lifecycle != nil && journal.lifecycle.native != nil {
		if handled, pending, delay := outbox.processProtectedCreationLinkLocked(cfg, journal.lifecycle.native); handled {
			outbox.mu.Unlock()
			return pending, delay
		}
	}
	entry := *outbox.state.Active
	if sourceDeliveryEntryRequiresProbe(entry) {
		entry.ProbeAttempts++
		entry.State = "probing_receipt"
		entry.FailureCode = ""
		*outbox.state.Active = entry
		if err := outbox.persistLocked(); err != nil {
			outbox.mu.Unlock()
			return true, outbox.retryDelay(entry.ProbeAttempts)
		}
		outbox.mu.Unlock()

		ctx := outbox.server.backgroundCtx
		if ctx == nil {
			ctx = context.Background()
		}
		probe, probeErr := outbox.probe(ctx, cfg, sourceDeliveryEntryContract(&entry))

		outbox.mu.Lock()
		if outbox.state.Active == nil || sourceDeliveryEntryID(outbox.state.Active) != sourceDeliveryEntryID(&entry) {
			pending := outbox.state.Active != nil
			outbox.mu.Unlock()
			return pending, 0
		}
		active := outbox.state.Active
		if probeErr != nil {
			active.State = "receipt_probe_inconclusive"
			active.OutcomeUnknown = true
			active.FailureCode = sourceDeliveryReceiptProbeFailureCode(probeErr)
			_ = outbox.persistLocked()
			attempts := active.ProbeAttempts
			outbox.mu.Unlock()
			return true, outbox.retryDelay(attempts)
		}
		switch probe.Status {
		case sourceDeliveryReceiptApplied, sourceDeliveryReceiptSuperseded:
			input := sourceDeliveryEntryContract(&entry)
			confirmed := probe.Status == sourceDeliveryReceiptApplied && probe.PendingProducts == 0 && probe.DeferredProducts == 0 &&
				input != nil && validateSourceDeliveryReceiptProbe(probe, input) == nil
			if err := outbox.retainNativeCatalogHeadLocked(entry, confirmed); err != nil {
				outbox.mu.Unlock()
				return true, outbox.retryDelay(entry.ProbeAttempts)
			}
			if confirmed {
				outbox.applyTrackedCatalogReceiptLocked(entry, probe)
			}
			pending, persistErr := outbox.completeActiveLocked(entry, probe.Source)
			outbox.mu.Unlock()
			if persistErr != nil {
				return true, outbox.retryDelay(entry.ProbeAttempts)
			}
			return pending, 0
		case sourceDeliveryReceiptPending:
			active.State = "receipt_pending"
			active.OutcomeUnknown = false
			active.FailureCode = ""
			_ = outbox.persistLocked()
			attempts := active.ProbeAttempts
			outbox.mu.Unlock()
			return true, outbox.retryDelay(attempts)
		case sourceDeliveryReceiptNotFound:
			// The authoritative receiver has proved that this exact event was not
			// accepted. One write attempt is now safe; another uncertain outcome
			// returns to receipt probing before any further write.
			active.State = "pending"
			active.OutcomeUnknown = false
			active.FailureCode = ""
			if err := outbox.persistLocked(); err != nil {
				outbox.mu.Unlock()
				return true, outbox.retryDelay(active.ProbeAttempts)
			}
			entry = *active
			outbox.mu.Unlock()
		default:
			active.State = "receipt_probe_inconclusive"
			active.OutcomeUnknown = true
			active.FailureCode = "receipt_probe_invalid"
			_ = outbox.persistLocked()
			attempts := active.ProbeAttempts
			outbox.mu.Unlock()
			return true, outbox.retryDelay(attempts)
		}
	} else {
		outbox.mu.Unlock()
	}

	outbox.mu.Lock()
	if outbox.state.Active == nil || sourceDeliveryEntryID(outbox.state.Active) != sourceDeliveryEntryID(&entry) {
		pending := outbox.state.Active != nil
		outbox.mu.Unlock()
		return pending, 0
	}
	trackedEvidence := outbox.prepareTrackedCatalogLocked(cfg, entry)
	entry.Attempts++
	entry.State = "attempting"
	entry.OutcomeUnknown = true
	entry.FailureCode = ""
	*outbox.state.Active = entry
	if err := outbox.persistLocked(); err != nil {
		outbox.mu.Unlock()
		return true, outbox.retryDelay(entry.Attempts)
	}
	outbox.mu.Unlock()

	// The outbox owns retry policy. Disable the transport's legacy in-call
	// retries so an ambiguous first attempt can never be repeated before the
	// authoritative receipt probe runs.
	deliveryConfig := cfg
	deliveryConfig.SendUpdates.RetryAttempts = 1
	entry.Event.SourceObservedAt = entry.SourceObservedAt
	if entry.Event.SourceObservedAt.IsZero() || entry.Event.SourceObservedAt.After(entry.PreparedAt) {
		entry.Event.SourceObservedAt = entry.PreparedAt
	}
	result, terminalCode, dispatchErr := outbox.deliver(deliveryConfig, entry.Event, entry.PreparedAt, entry.QueuedAt)
	success := dispatchErr == nil && terminalCode == "receipt_received"
	nativeComplete := success && nativeCatalogReceiptComplete(result, sourceDeliveryEntryContract(&entry))
	var trackedReceipt sourceDeliveryReceiptProbe
	var trackedReceiptOK bool
	if nativeComplete && trackedEvidence {
		// Actual catalog delivery completed; use the existing bounded
		// authenticated status read, never another write, for the stronger
		// exact typed evidence required by the optional tracked crosswalk.
		ctx := outbox.server.backgroundCtx
		if ctx == nil {
			ctx = context.Background()
		}
		bounded, cancel := context.WithTimeout(ctx, 2*time.Second)
		var err error
		trackedReceipt, err = outbox.probe(bounded, cfg, sourceDeliveryEntryContract(&entry))
		cancel()
		trackedReceiptOK = err == nil
	}
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	if outbox.state.Active == nil || sourceDeliveryEntryID(outbox.state.Active) != sourceDeliveryEntryID(&entry) {
		return outbox.state.Active != nil, 0
	}
	if success {
		completedSource := sourceDeliveryEntryContract(&entry).Source
		if result.Delivery != nil {
			completedSource = result.Delivery.Source
		}
		if err := outbox.retainNativeCatalogHeadLocked(entry, nativeComplete); err != nil {
			return true, outbox.retryDelay(entry.Attempts)
		}
		if trackedReceiptOK {
			outbox.applyTrackedCatalogReceiptLocked(entry, trackedReceipt)
		}
		pending, err := outbox.completeActiveLocked(entry, completedSource)
		if err != nil {
			return true, outbox.retryDelay(entry.Attempts)
		}
		return pending, 0
	}

	active := outbox.state.Active
	if terminalCode == "delivery_pending" {
		active.State = "receipt_pending"
		active.OutcomeUnknown = false
		active.FailureCode = ""
		if persistErr := outbox.persistLocked(); persistErr != nil {
			log.Printf("Failed to persist source delivery pending-receipt state")
		}
		return true, outbox.retryDelay(active.Attempts)
	}
	active.State = "pending"
	active.OutcomeUnknown = terminalCode != "delivery_failed"
	if result.OutcomeUnknown != nil && *result.OutcomeUnknown {
		active.OutcomeUnknown = true
	}
	if active.OutcomeUnknown {
		active.State = "outcome_unknown"
	}
	active.FailureCode = safeOutboxFailureCode(result.FailureCode, terminalCode)
	if persistErr := outbox.persistLocked(); persistErr != nil {
		log.Printf("Failed to persist source delivery recovery state")
	}
	return true, outbox.retryDelay(active.Attempts)
}

func sourceDeliveryEntryRequiresProbe(entry sourceDeliveryOutboxEntry) bool {
	if entry.OutcomeUnknown {
		return true
	}
	switch entry.State {
	case "attempting", "outcome_unknown", "probing_receipt", "receipt_pending", "receipt_probe_inconclusive":
		return true
	default:
		return false
	}
}

func (outbox *sourceDeliveryOutbox) completeActiveLocked(entry sourceDeliveryOutboxEntry, completedSource canonical.Source) (bool, error) {
	if outbox.state.Active == nil || sourceDeliveryEntryID(outbox.state.Active) != sourceDeliveryEntryID(&entry) {
		return outbox.state.Active != nil, nil
	}
	previousState := outbox.state
	completedDestinationKey := outbox.state.DestinationKey
	outbox.state.Active = outbox.state.Latest
	outbox.state.Latest = nil
	if outbox.state.Active != nil && outbox.state.Active.Event.SnapshotContract != nil && outbox.state.Active.Event.SnapshotContract.Source.SameIdentity(completedSource) {
		outbox.state.Active = nil
	}
	if outbox.state.Active == nil {
		outbox.state.DestinationKey = ""
	}
	if err := outbox.persistLocked(); err != nil {
		outbox.state = previousState
		return true, err
	}
	outbox.deliveredDestinationKey = completedDestinationKey
	return outbox.state.Active != nil, nil
}

func (outbox *sourceDeliveryOutbox) retryDelay(attempt int) time.Duration {
	base := outbox.retryBase
	if base <= 0 {
		base = time.Second
	}
	shift := attempt - 1
	if shift < 0 {
		shift = 0
	}
	if shift > 8 {
		shift = 8
	}
	delay := base * time.Duration(1<<shift)
	if delay > sourceDeliveryRetryMaximum {
		return sourceDeliveryRetryMaximum
	}
	return delay
}

func safeOutboxFailureCode(values ...string) string {
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || len(value) > 96 {
			continue
		}
		valid := true
		for _, r := range value {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_') {
				valid = false
				break
			}
		}
		if valid {
			return value
		}
	}
	return "delivery_failed"
}

func (outbox *sourceDeliveryOutbox) signal() {
	select {
	case outbox.wake <- struct{}{}:
	default:
	}
}

func (outbox *sourceDeliveryOutbox) status() map[string]interface{} {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	result := map[string]interface{}{
		"pending":   outbox.state.Active != nil,
		"coalesced": outbox.state.Latest != nil,
	}
	if outbox.coordinator != nil {
		result["coordinator_producer"] = outbox.coordinator.status()
	}
	if active := outbox.state.Active; active != nil {
		for key, value := range sourceDeliveryStatusEntry(active) {
			result[key] = value
		}
	}
	if j := outbox.productCreations; j != nil && j.lifecycle != nil && j.lifecycle.stream != nil && j.lifecycle.stream.trackUpdates {
		var observed, queued int
		for _, record := range j.state.Seen {
			if record == nil {
				continue
			}
			if record.TrackedObserved != nil {
				observed++
			}
			if record.TrackedQueued != nil {
				queued++
			}
		}
		result["tracked_product_updates"] = map[string]any{
			"enabled": true, "observed_count": observed, "queued_count": queued, "reserved": j.state.TrackedPending != nil,
		}
	}
	if latest := outbox.state.Latest; latest != nil {
		result["coalesced_latest"] = sourceDeliveryStatusEntry(latest)
	}
	if outbox.nativeOrderWatchState != "" {
		order := map[string]interface{}{"state": outbox.nativeOrderWatchState, "baseline_seeded": false, "captured_count": 0, "authority_hold_count": 0}
		if j := outbox.productCreations; j != nil && j.state.NativeOrders != nil {
			count, held := 0, 0
			for _, entry := range j.state.NativeOrders.Seen {
				if entry.Reason == "captured" {
					count++
				}
				if entry.Reason == "authority_hold" {
					held++
				}
			}
			order["baseline_seeded"], order["captured_count"], order["authority_hold_count"] = true, count, held
		}
		result["native_order_capture"] = order
	}
	if outbox.nativeInvoicePDFWatchState != "" {
		pdf := map[string]interface{}{"state": outbox.nativeInvoicePDFWatchState, "baseline_seeded": false, "ready_count": 0}
		if j := outbox.productCreations; j != nil && j.state.NativeInvoicePDFs != nil {
			count := 0
			for _, raw := range j.state.NativeInvoicePDFs.Digests {
				if raw != "" {
					count++
				}
			}
			pdf["baseline_seeded"], pdf["ready_count"] = true, count
			if j.lifecycle != nil {
				pdf["stream_enabled"] = j.lifecycle.stream.permitsInvoicePDFOffer(j.state)
			}
			if stream := j.state.NativeInvoicePDFStream; stream != nil {
				pdf["stream_receipts"], pdf["stream_pending"] = len(stream.Received), stream.Pending != nil
			}
		}
		result["native_invoice_pdf_capture"] = pdf
	}
	if outbox.streamWake != nil {
		if closes := outbox.streamCloseHistory.snapshot(); len(closes) != 0 {
			result["lifecycle_stream_recent_closes"] = closes
		}
	}
	if j := outbox.productCreations; stageTrackedWooOn(j) {
		phase := ""
		if j.state.TrackedWooOffer != nil {
			phase = j.state.TrackedWooOffer.Phase
		}
		result["tracked_woo_custody"] = map[string]interface{}{"enabled": true, "reservation_phase": phase}
	}
	if j := outbox.productCreations; j != nil && j.lifecycle != nil && j.lifecycle.stream != nil && j.lifecycle.stream.trackStockReorder {
		var observed, below, queued int
		offered := false
		if stock := j.state.StockReorder; stock != nil {
			observed, queued, offered = len(stock.Observed), len(stock.Queued), stock.Pending != nil
			for _, raw := range stock.Observed {
				if pair, ok := stockReorderPair(raw); ok && pair.Stock < pair.Point {
					below++
				}
			}
		}
		result["stock_reorder"] = map[string]any{"enabled": true, "observed_count": observed,
			"below_count": below, "queued_count": queued, "offered": offered, "observer_unavailable": outbox.stockReorderUnavailable}
	}
	if journal := outbox.productCreations; journal != nil {
		result["product_creation_capture"] = map[string]any{
			"baseline_seeded": journal.state.Seen != nil,
			"captured_count":  journal.captured,
		}
	}
	return result
}

func sourceDeliveryStatusEntry(entry *sourceDeliveryOutboxEntry) map[string]interface{} {
	result := map[string]interface{}{
		"state":           entry.State,
		"attempts":        entry.Attempts,
		"probe_attempts":  entry.ProbeAttempts,
		"failure_code":    entry.FailureCode,
		"outcome_unknown": entry.OutcomeUnknown,
	}
	if transmitted := sourceDeliveryEntryContract(entry); transmitted != nil {
		result["event_id"] = transmitted.EventID
		result["source"] = canonical.Source{
			ID:       transmitted.Source.ID,
			Dataset:  transmitted.Source.Dataset,
			Revision: transmitted.Source.Revision,
		}
		result["generated_at"] = transmitted.GeneratedAt
	}
	return result
}

func (outbox *sourceDeliveryOutbox) load() error {
	info, err := os.Lstat(outbox.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || info.Size() > sourceDeliveryOutboxMaxBytes {
		return errSourceDeliveryOutbox
	}
	file, err := os.Open(outbox.path)
	if err != nil {
		return errSourceDeliveryOutbox
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, sourceDeliveryOutboxMaxBytes+1))
	if err != nil || len(data) > sourceDeliveryOutboxMaxBytes {
		return errSourceDeliveryOutbox
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var state sourceDeliveryOutboxState
	if decoder.Decode(&state) != nil || decoder.Decode(new(any)) != io.EOF || validateSourceDeliveryOutboxState(state) != nil {
		return errSourceDeliveryOutbox
	}
	outbox.state = state
	return nil
}

func validateSourceDeliveryOutboxState(state sourceDeliveryOutboxState) error {
	if state.Schema != sourceDeliveryOutboxSchema {
		return errSourceDeliveryOutbox
	}
	if state.Active == nil {
		if state.Latest != nil || state.DestinationKey != "" {
			return errSourceDeliveryOutbox
		}
		return nil
	}
	if len(state.DestinationKey) != sha256.Size*2 {
		return errSourceDeliveryOutbox
	}
	if state.Latest != nil && state.Latest.ProtectedCreationLink {
		return errSourceDeliveryOutbox
	}
	if _, err := hex.DecodeString(state.DestinationKey); err != nil {
		return errSourceDeliveryOutbox
	}
	for _, entry := range []*sourceDeliveryOutboxEntry{state.Active, state.Latest} {
		if entry == nil {
			continue
		}
		if entry.Attempts < 0 || entry.ProbeAttempts < 0 || entry.PreparedAt.IsZero() || entry.QueuedAt.IsZero() || entry.QueuedAt.Before(entry.PreparedAt) {
			return errSourceDeliveryOutbox
		}
		if entry.ProtectedNextProbeAt != nil && (!entry.ProtectedCreationLink || !entry.OutcomeUnknown || entry.ProbeAttempts == 0 || entry.ProtectedNextProbeAt.IsZero()) {
			return errSourceDeliveryOutbox
		}
		if entry.CreationContinuation != nil && (!entry.ProtectedCreationLink || !entry.CreationContinuation.valid(entry.Event.SnapshotContract)) {
			return errSourceDeliveryOutbox
		}
		switch entry.State {
		case "pending", "attempting", "outcome_unknown", "configuration_changed", "probing_receipt", "receipt_pending", "receipt_probe_inconclusive":
		default:
			return errSourceDeliveryOutbox
		}
		if err := validateSourceDeliveryContracts(entry.Event.Contract, entry.Event.SnapshotContract); err != nil {
			return errSourceDeliveryOutbox
		}
		if entry.TransmittedContract != nil && sourceDeliveryEntryContract(entry) == nil {
			return errSourceDeliveryOutbox
		}
	}
	return nil
}

func (outbox *sourceDeliveryOutbox) migrateTransmittedContractsIfLegacy(cfg appconfig.Config) error {
	if outbox.coordinator != nil {
		return nil
	}
	return outbox.migrateTransmittedContracts(cfg)
}
func (outbox *sourceDeliveryOutbox) migrateTransmittedContracts(cfg appconfig.Config) error {
	if outbox.state.Active == nil {
		return nil
	}
	// A changed destination/configuration must remain fail-closed. Its entries
	// cannot be rebound to a different transport selection policy.
	if sourceDeliveryDestinationKey(cfg) != outbox.state.DestinationKey {
		return nil
	}
	changed := false
	for _, entry := range []*sourceDeliveryOutboxEntry{outbox.state.Active, outbox.state.Latest} {
		if entry == nil {
			continue
		}
		transmitted := sourceDeliveryTransmittedContract(cfg.SendUpdates, entry.Event)
		if !sourceDeliveryContractBelongsToEvent(transmitted, entry.Event) {
			return errSourceDeliveryOutbox
		}
		if entry.TransmittedContract == nil || entry.TransmittedContract.EventID != transmitted.EventID || !entry.TransmittedContract.Source.SameIdentity(transmitted.Source) || entry.TransmittedContract.GeneratedAt != transmitted.GeneratedAt {
			entry.TransmittedContract = &sourceDeliveryContractIdentity{EventID: transmitted.EventID, Source: transmitted.Source, GeneratedAt: transmitted.GeneratedAt}
			changed = true
		}
	}
	if changed {
		return outbox.persistLocked()
	}
	return nil
}

func (outbox *sourceDeliveryOutbox) persistLocked() error {
	outbox.state.Schema = sourceDeliveryOutboxSchema
	return persistSourceDeliveryState(outbox.path, ".source-delivery-outbox-*.tmp", outbox.state, sourceDeliveryOutboxMaxBytes, errSourceDeliveryOutbox)
}

// Persist rollback-compatible source state with an atomic, synced file replace.
func persistSourceDeliveryState(path, pattern string, state any, maxBytes int, failure error) error {
	data, err := json.Marshal(state)
	if err != nil || len(data) > maxBytes {
		return failure
	}
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return failure
	}
	temporary, err := os.CreateTemp(directory, pattern)
	if err != nil {
		return failure
	}
	temporaryPath := temporary.Name()
	removeTemporary := true
	defer func() {
		if removeTemporary {
			_ = os.Remove(temporaryPath)
		}
	}()
	if err := temporary.Chmod(0600); err != nil {
		_ = temporary.Close()
		return failure
	}
	if n, err := temporary.Write(data); err != nil || n != len(data) {
		_ = temporary.Close()
		return failure
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return failure
	}
	if err := temporary.Close(); err != nil {
		return failure
	}
	if err := replaceSourceDeliveryOutboxFile(temporaryPath, path); err != nil {
		return fmt.Errorf("%w: replace", failure)
	}
	removeTemporary = false
	return nil
}
