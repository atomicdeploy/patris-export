package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const (
	sourceProductCreationsSchema       = "patris.source-product-creations/v2"
	sourceProductLifecycleSchema       = "patris.source-product-creations/v3"
	sourceProductCreationLinkSchema    = "patris.source-product-creations/v4"
	sourceProductCreationsLegacySchema = "patris.source-product-creations/v1"
	sourceProductCreationsLimit        = 36 << 20
)

var (
	errSourceProductCreations          = errors.New("source_product_creations_unavailable")
	errSourceProductCreationsLegacyIDs = errors.New("source_product_creations_legacy_prefixed_ids: existing capture journal was not modified; keep capture disabled until reconciliation")
	errSourceProductLifecycleScope     = errors.New("source_product_lifecycle_scope_mismatch: existing capture journal was not modified")
)

// sourceProductCreations is owned by sourceDeliveryOutbox.mu. Its file is
// separate so older binaries can still open the existing catalog outbox.
type sourceProductCreations struct {
	path                 string
	state                sourceProductCreationsState
	captured             int
	lifecycle            *sourceLifecycleBinding
	stockReorderObserved bool // an observed local floor in this process, not proof about downtime
}

type sourceProductCreationsState struct {
	Schema         string `json:"schema"`
	SourceID       string `json:"source_id"`
	Dataset        string `json:"dataset"`
	LifecycleScope string `json:"lifecycle_scope,omitempty"`
	// Null values are silently recorded identities. Non-null values represent
	// immutable first observations awaiting a future broker handoff.
	Seen map[string]*sourceProductCreation `json:"seen"`
	// Reserved wire anchors are stored once per catalog body, not once per
	// Code. They do not prove a successful send or Woo commit.
	CatalogAnchors         map[string]sourceCreationLinkAnchor `json:"catalog_anchors,omitempty"`
	NativeHead             *sourceNativeCatalogHead            `json:"native_head,omitempty"`
	Stream                 *sourceCreationStreamState          `json:"lifecycle_stream,omitempty"`
	TrackedPending         *sourceTrackedProductPending        `json:"tracked_pending,omitempty"`
	TrackedWooOffer        *sourceTrackedWooOffer              `json:"tracked_woo_offer,omitempty"`
	StockReorder           *sourceStockReorderState            `json:"stock_reorder,omitempty"`
	NativeOrders           *nativePatrisOrderState             `json:"native_orders,omitempty"`
	NativeOrderStream      *nativePatrisOrderStreamState       `json:"native_order_stream,omitempty"`
	NativeInvoicePDFs      *nativeInvoicePDFState              `json:"native_invoice_pdfs,omitempty"`
	NativeInvoicePDFStream *nativeInvoicePDFStreamState        `json:"native_invoice_pdf_stream,omitempty"`
	// First native-proof input from which the local-only Patris projection
	// was qualified. This is not a new receiver receipt or a Woo marker.
	LocalPatrisInput *sourceDeliveryContractIdentity `json:"local_patris_input,omitempty"`
}

type sourceProductCreation struct {
	EventID          string                          `json:"event_id"`
	SourceRevision   string                          `json:"source_revision"`
	SnapshotEventID  string                          `json:"snapshot_event_id"`
	ObservedAt       time.Time                       `json:"source_observed_at"`
	Delivery         *sourceLifecycleRecord          `json:"lifecycle,omitempty"`
	Witness          *sourceCreationWitness          `json:"capture_witness,omitempty"`
	CatalogAnchor    string                          `json:"catalog_anchor,omitempty"`
	NativeWitness    *sourceNativeWitness            `json:"native_witness,omitempty"`
	StreamSequence   uint64                          `json:"stream_sequence,omitempty"`
	TrackedHead      *sourceTrackedProductStoredHead `json:"tracked_head,omitempty"`
	TrackedObserved  *sourceTrackedObservation       `json:"tracked_observed,omitempty"`
	TrackedQueued    *sourceTrackedObservation       `json:"tracked_queued,omitempty"`
	TrackedCatalog   *sourceTrackedCatalogBinding    `json:"tracked_catalog,omitempty"`
	TrackedWooResult *sourceTrackedWooResult         `json:"tracked_woo_result,omitempty"`
}

// Store only the parts not already retained on the creation record itself.
// The original message's exact bytes, scope, snapshot ID and revision do not
// change and are never regenerated from this witness.
type sourceCreationWitness struct {
	GeneratedAt     string `json:"generated_at"`
	RecordHash      string `json:"record_hash"`
	PublicFactsJSON string `json:"public_facts_json,omitempty"`
	PrivateRowJSON  string `json:"private_first_row_json,omitempty"`
	PrivateRowSHA   string `json:"private_first_row_sha256,omitempty"`
	StaffFactsJSON  string `json:"private_stream_facts_json,omitempty"`
	StaffFactsSHA   string `json:"private_stream_facts_sha256,omitempty"`
}

func (w *sourceCreationWitness) valid() bool {
	if w == nil || !validDiscoveryDigest(w.RecordHash) {
		return false
	}
	if w.PublicFactsJSON != "" {
		if _, ok := decodeSourceCreationPublicFacts(w.PublicFactsJSON); !ok {
			return false
		}
	}
	if (w.PrivateRowJSON == "") != (w.PrivateRowSHA == "") || len(w.PrivateRowJSON) > sourcePrivateFirstRowMaxBytes ||
		(w.PrivateRowJSON != "" && w.PrivateRowSHA != "sha256:"+lifecycleHash([]byte(w.PrivateRowJSON))) {
		return false
	}
	if _, ok := w.streamStaffFacts(); !ok {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, w.GeneratedAt)
	return err == nil
}

func openSourceProductCreations(path string) (*sourceProductCreations, error) {
	return openSourceProductCreationsWithLifecycle(path, nil)
}

func openSourceProductCreationsWithLifecycle(path string, binding *sourceLifecycleBinding) (*sourceProductCreations, error) {
	if binding != nil {
		if !binding.valid() {
			return nil, errSourceProductLifecycleScope
		}
		owned := *binding
		owned.channels = slices.Clone(binding.channels)
		binding = &owned
	}
	journal := &sourceProductCreations{path: path, lifecycle: binding}
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return journal, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > sourceProductCreationsLimit {
		return nil, errSourceProductCreations
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errSourceProductCreations
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, sourceProductCreationsLimit+1))
	if err != nil || len(data) > sourceProductCreationsLimit || !uniqueSourceCreationJournalKeys(data) {
		return nil, errSourceProductCreations
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&journal.state) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errSourceProductCreations
	}
	// An earlier opt-in draft stored prefixed IDs. Changing one in place
	// changes its identity to a consumer and can cause a second delivery.
	if journal.state.Schema == sourceProductCreationsLegacySchema {
		return nil, errSourceProductCreationsLegacyIDs
	}
	if !validSourceProductCreations(journal.state) {
		return nil, errSourceProductCreations
	}
	if journal.state.Schema != binding.journalSchema() ||
		binding != nil && journal.state.LifecycleScope != binding.scope {
		return nil, errSourceProductLifecycleScope
	}
	// No in-place stream epoch creation from older V4 history. Neither the
	// consumer nor the admitted channels can be replaced inside an epoch.
	// A grant-bearing epoch cannot fall back to silent capture on restart.
	if binding != nil && binding.stream != nil {
		if journal.state.Stream == nil || journal.state.Stream.ConsumerID != binding.stream.consumerID ||
			journal.state.Stream.TelegramGranted != binding.stream.notifyTelegram {
			return nil, errSourceProductLifecycleScope
		}
	} else if journal.state.Stream != nil && journal.state.Stream.TelegramGranted {
		return nil, errSourceProductLifecycleScope
	}
	for _, event := range journal.state.Seen {
		if event != nil {
			journal.captured++
		}
	}
	return journal, nil
}

// encoding/json's struct decoder accepts duplicate keys (including different
// spellings of the same escaped key). A later null or state must not silently
// replace an already-seen identity or an unconfirmed delivery on restart.
func uniqueSourceCreationJournalKeys(data []byte) bool {
	if !wellFormedSourceCreationJournalStrings(data) {
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return false
	}
	return uniqueSourceCreationJournalObject(dec, 1) && dec.Decode(new(any)) == io.EOF
}

// Go's JSON decoder also turns unpaired escaped UTF-16 surrogates into U+FFFD.
// Reject that lossy input before token decoding, but preserve an intentional
// U+FFFD, a valid surrogate pair, or an escaped backslash followed by "u".
// The JSON decoder still checks syntax and the schema after this scan.
func wellFormedSourceCreationJournalStrings(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	quoted := false
	for i := 0; i < len(data); i++ {
		if data[i] == '"' {
			quoted = !quoted
			continue
		}
		if !quoted || data[i] != '\\' {
			continue
		}
		i++
		if i >= len(data) {
			return false
		}
		if data[i] != 'u' {
			continue
		}
		unit, ok := sourceCreationJournalCodeUnit(data[i+1:])
		if !ok || (unit >= 0xdc00 && unit <= 0xdfff) {
			return false
		}
		i += 4
		if unit < 0xd800 || unit > 0xdbff {
			continue
		}
		if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
			return false
		}
		low, ok := sourceCreationJournalCodeUnit(data[i+3:])
		if !ok || low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return !quoted
}

func sourceCreationJournalCodeUnit(data []byte) (uint16, bool) {
	if len(data) < 4 {
		return 0, false
	}
	var decoded [2]byte
	if _, err := hex.Decode(decoded[:], data[:4]); err != nil {
		return 0, false
	}
	return uint16(decoded[0])<<8 | uint16(decoded[1]), true
}

func uniqueSourceCreationJournalObject(dec *json.Decoder, depth int) bool {
	// Current journal schemas contain objects and scalars only (frozen
	// event bytes are base64), with at most four object levels.
	if depth > 4 {
		return false
	}
	keys := make(map[string]struct{})
	for dec.More() {
		token, err := dec.Token()
		key, ok := token.(string)
		if _, duplicate := keys[key]; err != nil || !ok || duplicate {
			return false
		}
		// Only `seen` has arbitrary, exact Product Code keys. Require schema
		// member spellings elsewhere so case-folded aliases cannot overwrite.
		if depth != 2 {
			for _, c := range key {
				if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' {
					return false
				}
			}
		}
		keys[key] = struct{}{}
		value, err := dec.Token()
		if err != nil {
			return false
		}
		if delimiter, ok := value.(json.Delim); ok && (delimiter != '{' || !uniqueSourceCreationJournalObject(dec, depth+1)) {
			return false
		}
	}
	token, err := dec.Token()
	return err == nil && token == json.Delim('}')
}

func validSourceProductCreations(state sourceProductCreationsState) bool {
	creationLink := state.Schema == sourceProductCreationLinkSchema
	lifecycle := creationLink || state.Schema == sourceProductLifecycleSchema
	if (!lifecycle && (state.Schema != sourceProductCreationsSchema || state.LifecycleScope != "")) ||
		(lifecycle && !validLifecycleText(state.LifecycleScope)) || state.Seen == nil || !validDiscoveryKey(state.SourceID) || !validDiscoveryKey(state.Dataset) {
		return false
	}
	if state.NativeHead != nil && (!creationLink || state.NativeHead.Input.Source.ID != state.SourceID || state.NativeHead.Input.Source.Dataset != state.Dataset || !state.NativeHead.valid()) {
		return false
	}
	if proof := state.LocalPatrisInput; proof != nil {
		if _, ok := continuationTime(*proof); !ok || !creationLink || state.Stream == nil || proof.Source.ID != state.SourceID || proof.Source.Dataset != state.Dataset {
			return false
		}
	}
	if state.TrackedWooOffer != nil && (!creationLink || !state.TrackedWooOffer.valid(state)) {
		return false
	}
	if state.NativeOrders != nil && (!creationLink || state.Stream == nil || !state.NativeOrders.valid(state.SourceID)) {
		return false
	}
	if state.NativeInvoicePDFs != nil && (!creationLink || state.Stream == nil || !state.NativeInvoicePDFs.valid(state.SourceID)) {
		return false
	}
	for code, event := range state.Seen {
		if !validDiscoveryKey(code) {
			return false
		}
		if event != nil {
			if event.EventID != sourceProductCreationID(state.SourceID, state.Dataset, code) || event.ObservedAt.IsZero() ||
				!validDiscoveryDigest(event.SourceRevision) || !validDiscoveryDigest(event.SnapshotEventID) ||
				(lifecycle && !event.Delivery.valid(state, code, event)) || (!lifecycle && event.Delivery != nil) ||
				(creationLink && !event.Witness.valid()) || (!creationLink && (event.Witness != nil || event.CatalogAnchor != "" || event.NativeWitness != nil)) ||
				(event.NativeWitness != nil && event.CatalogAnchor == "") ||
				(event.TrackedWooResult != nil &&
					(!creationLink || state.Stream == nil || !state.Stream.TelegramGranted || event.TrackedHead == nil ||
						!event.TrackedWooResult.valid())) ||
				(event.Witness != nil && event.Witness.StaffFactsJSON != "" &&
					(state.Stream == nil || !state.Stream.TelegramGranted || event.StreamSequence == 0)) {
				return false
			}
		}
	}
	return validSourceCreationLinkAnchors(state) && validSourceCreationStream(state)
}

func validDiscoveryKey(key string) bool {
	return key != "" && len(key) <= 191 && strings.TrimSpace(key) == key
}

func validDiscoveryDigest(value string) bool {
	digest, ok := strings.CutPrefix(value, "sha256:")
	if !ok || len(digest) != sha256.Size*2 || digest != strings.ToLower(digest) {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

// Source revisions and timestamps are evidence, not the creation identity.
// Canonical exact strings are encoded as a tuple, without delimiter ambiguity
// or numeric conversion of Product Code (which could strip leading zeroes).
func sourceProductCreationID(sourceID, dataset, code string) string {
	data, _ := json.Marshal([4]string{"product.created", sourceID, dataset, code})
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

// observe uses the full, verified snapshot from the catalog outbox. Local
// delta tombstones are used only to suppress false creations on reappearance.
// The watcher supplies this synchronously before publication. No caller can
// turn an inbound network replay or a manual dispatch into a new observation.
func (journal *sourceProductCreations) observe(snapshot *canonical.Envelope, deleted []canonical.Tombstone, observedAt time.Time) error {
	return journal.observeAt(snapshot, deleted, observedAt, observedAt)
}

func (journal *sourceProductCreations) observeAt(snapshot *canonical.Envelope, deleted []canonical.Tombstone, observedAt, committedAt time.Time) error {
	return journal.observeWithNativeHead(snapshot, deleted, observedAt, committedAt, nil)
}

func (journal *sourceProductCreations) observeWithNativeHead(snapshot *canonical.Envelope, deleted []canonical.Tombstone, observedAt, committedAt time.Time, initialHead *sourceNativeCatalogHead) error {
	return journal.observeWithInputProof(snapshot, deleted, observedAt, committedAt, initialHead, nil)
}

func (journal *sourceProductCreations) observeWithInputProof(snapshot *canonical.Envelope, deleted []canonical.Tombstone, observedAt, committedAt time.Time, initialHead *sourceNativeCatalogHead, localProof *sourceDeliveryContractIdentity) error {
	seed := journal.state.Seen == nil
	candidate := journal.state
	if seed {
		candidate = sourceProductCreationsState{
			Schema: journal.lifecycle.journalSchema(), SourceID: snapshot.Source.ID,
			Dataset: snapshot.Source.Dataset, Seen: make(map[string]*sourceProductCreation), NativeHead: initialHead,
		}
		if journal.lifecycle != nil {
			candidate.LifecycleScope = journal.lifecycle.scope
			if journal.lifecycle.stream != nil {
				candidate.Stream = &sourceCreationStreamState{
					ConsumerID:      journal.lifecycle.stream.consumerID,
					TelegramGranted: journal.lifecycle.stream.notifyTelegram,
				}
			}
		}
	} else if candidate.SourceID != snapshot.Source.ID || candidate.Dataset != snapshot.Source.Dataset {
		return errSourceProductCreations
	}
	additions := make(map[string]*sourceProductCreation)
	captured := 0
	var categories map[string]*canonical.Category
	record := func(code string, product *canonical.Product) {
		if _, ok := candidate.Seen[code]; ok {
			return
		}
		if _, ok := additions[code]; ok {
			return
		}
		additions[code] = nil
		if !seed && product != nil {
			captured++
			creation := &sourceProductCreation{
				EventID:        sourceProductCreationID(candidate.SourceID, candidate.Dataset, code),
				SourceRevision: snapshot.Source.Revision, SnapshotEventID: snapshot.EventID,
				ObservedAt: observedAt.UTC(),
			}
			if candidate.Schema == sourceProductCreationLinkSchema {
				creation.Witness = &sourceCreationWitness{
					GeneratedAt: snapshot.GeneratedAt, RecordHash: product.RecordHash,
					PublicFactsJSON: captureSourceCreationPublicFacts(product),
				}
				if journal.lifecycle.native != nil {
					creation.Witness.sealPrivateFirstRecord(product)
					if candidate.Stream != nil && candidate.Stream.TelegramGranted && creation.Witness.PrivateRowJSON != "" {
						if categories == nil {
							categories = indexFirstCaptureCategories(snapshot.Categories)
						}
						creation.Witness.sealStreamStaffFacts(product, categories[product.CategoryCode])
					}
				}
			}
			additions[code] = creation
		}
	}
	// Mark every already-observed protected identity silently. Resolving a
	// classification or quarantine later is not a new product creation.
	for _, category := range snapshot.Categories {
		record(category.CategoryCode, nil)
	}
	for _, codes := range [][]string{snapshot.ExcludedCodes, snapshot.QuarantinedCodes} {
		for _, code := range codes {
			record(code, nil)
		}
	}
	for _, tombstone := range deleted {
		if tombstone.Deleted {
			record(tombstone.ProductCode, nil)
		}
	}
	for i := range snapshot.Products {
		record(snapshot.Products[i].ProductCode, &snapshot.Products[i])
	}
	if !seed && len(additions) == 0 {
		return nil
	}
	if captured != 0 && candidate.LocalPatrisInput == nil && localProof != nil {
		candidate.LocalPatrisInput = localProof
	}
	var stream *sourceCreationStreamState
	if candidate.Stream != nil && captured != 0 {
		copy := *candidate.Stream
		if uint64(captured) > ^uint64(0)-copy.Tail {
			return errSourceProductLifecycleScope
		}
		stream = &copy
		candidate.Stream = stream
	}
	if journal.lifecycle != nil && captured != 0 {
		for _, code := range slices.Sorted(maps.Keys(additions)) {
			if event := additions[code]; event != nil {
				event.Delivery = newSourceLifecycleRecord(candidate, code, event, committedAt, journal.lifecycle.channels)
				if stream != nil {
					stream.Tail++
					event.StreamSequence = stream.Tail
				}
			}
		}
	}
	candidate.Seen = maps.Clone(candidate.Seen)
	maps.Copy(candidate.Seen, additions)
	if err := journal.persist(candidate); err != nil {
		return err
	}
	journal.captured += captured
	return nil
}

func (journal *sourceProductCreations) persist(candidate sourceProductCreationsState) error {
	if !validSourceProductCreations(candidate) {
		return errSourceProductCreations
	}
	if err := persistSourceDeliveryState(journal.path, ".source-product-creations-*.tmp", candidate, sourceProductCreationsLimit, errSourceProductCreations); err != nil {
		return err
	}
	journal.state = candidate
	return nil
}
