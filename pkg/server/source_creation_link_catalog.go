package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"maps"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const (
	creationLinkRowsDomain     = "patris.product-creation-link.coverage.v1\n"
	creationLinkSenderDomain   = "patris.product-creation-link.sender-coverage.v1\n"
	creationLinkCatalogRowsMax = 10000
	creationLinkItemMax        = 8
)

type creationLinkCatalogTuple struct {
	SourceID    string `json:"source_id"`
	Dataset     string `json:"dataset"`
	EventID     string `json:"event_id"`
	Revision    string `json:"revision"`
	GeneratedAt string `json:"generated_at"`
}

type creationLinkCatalogCoverage struct {
	RowCount       int    `json:"row_count"`
	RowsSHA256     string `json:"rows_sha256"`
	RequiredBase64 string `json:"required_base64"`
}

type creationLinkCatalogFrame struct {
	Schema   string                      `json:"schema"`
	Catalog  creationLinkCatalogTuple    `json:"catalog"`
	Coverage creationLinkCatalogCoverage `json:"coverage"`
	Items    []sourceCreationLinkItem    `json:"items"`
}

type creationLinkCatalogWrapper struct {
	Schema      string `json:"schema"`
	FrameSHA256 string `json:"frame_sha256"`
	FrameBase64 string `json:"frame_base64"`
}

// creationLinkCatalogSelector is persisted as a unit by the admission owner
// before any external write. Its digest is of the original encoded body, not
// a receipt request, a normalized contract, or the outer WS envelope.
type creationLinkCatalogSelector struct {
	sourceDeliveryReceiptRequest
	CreationLink           string `json:"creation_link,omitempty"`
	LegacyCreationLink     string `json:"creation_link_v1,omitempty"`
	CatalogInputBodySHA256 string `json:"catalog_input_body_sha256"`
}

func (selector creationLinkCatalogSelector) opaque() string {
	if selector.LegacyCreationLink != "" {
		return selector.LegacyCreationLink
	}
	return selector.CreationLink
}

func (selector creationLinkCatalogSelector) legacy() bool {
	return selector.LegacyCreationLink != ""
}

type preparedCreationLinkCatalog struct {
	Body                 []byte
	Selector             creationLinkCatalogSelector
	SenderCoverageSHA256 string
	Framed               int
	Required             int
}

// prepareCreationLinkCatalog is pure. A caller must freeze the result in the
// existing durable catalog lane before transmission; this helper does not
// choose, send, probe, retry, or advance anything. The watcher journal remains
// the only source of first-seen identities and the first row witness.
func prepareCreationLinkCatalog(cfg updateout.Config, event updateout.Event, journal sourceProductCreationsState) (preparedCreationLinkCatalog, error) {
	cfg = updateout.Normalize(cfg)
	input := sourceDeliveryTransmittedContract(cfg, event)
	if input == nil || journal.Schema != sourceProductCreationLinkSchema || !validSourceProductCreations(journal) ||
		input.Source.ID != journal.SourceID || input.Source.Dataset != journal.Dataset || !validDiscoveryDigest(input.EventID) ||
		!validDiscoveryDigest(input.Source.Revision) || len(input.Products) > creationLinkCatalogRowsMax {
		return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
	}
	if _, err := time.Parse(time.RFC3339Nano, input.GeneratedAt); err != nil {
		return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
	}
	rows := make([][2]string, 0, len(input.Products))
	seen := make(map[string]bool, len(input.Products))
	required := make([]byte, (len(input.Products)+7)/8)
	items := make([]sourceCreationLinkItem, 0, creationLinkItemMax)
	nRequired := 0
	for i, row := range input.Products {
		if !validLifecycleText(row.ProductCode) || !validDiscoveryDigest(row.RecordHash) || seen[row.ProductCode] {
			return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
		}
		seen[row.ProductCode] = true
		rows = append(rows, [2]string{row.ProductCode, row.RecordHash})
		record := journal.Seen[row.ProductCode]
		if record == nil || record.Delivery.State == "committed" || record.NativeWitness.catalogCommitted() {
			continue
		}
		required[i/8] |= 1 << (i % 8)
		nRequired++
		// A changed row or an unknown/held admission must not be recast
		// as a fresh creation. It is still marked required in this INPUT.
		if record.CatalogAnchor == "" && record.Delivery.State == "pending" && record.Delivery.Admissions == 0 && record.Witness.RecordHash == row.RecordHash && len(items) < creationLinkItemMax {
			items = append(items, sourceCreationLinkForRecord(row.ProductCode, record))
		}
	}
	rowBytes, _ := json.Marshal(rows)
	frame := creationLinkCatalogFrame{
		Schema: "patris.product-creation-link.frame.v1",
		Catalog: creationLinkCatalogTuple{
			SourceID: input.Source.ID, Dataset: input.Source.Dataset, EventID: input.EventID,
			Revision: input.Source.Revision, GeneratedAt: input.GeneratedAt,
		},
		Coverage: creationLinkCatalogCoverage{
			RowCount: len(rows), RowsSHA256: "sha256:" + lifecycleHash(append([]byte(creationLinkRowsDomain), rowBytes...)),
			RequiredBase64: base64.StdEncoding.EncodeToString(required),
		},
		Items: items,
	}
	coverageBytes, _ := json.Marshal(frame.Coverage)
	for {
		frameBytes, _ := json.Marshal(frame)
		wrapper, _ := json.Marshal(creationLinkCatalogWrapper{
			Schema: "patris.product-creation-link.v1", FrameSHA256: lifecycleHash(frameBytes),
			FrameBase64: base64.StdEncoding.EncodeToString(frameBytes),
		})
		quoted, _ := json.Marshal(string(wrapper))
		if len(wrapper) <= 64<<10 && len(quoted) <= 64<<10 {
			body, err := updateout.EncodeProductSyncWithCreationLink(cfg, event, string(wrapper))
			if err != nil {
				return preparedCreationLinkCatalog{}, err
			}
			return preparedCreationLinkCatalog{
				Body: body,
				Selector: creationLinkCatalogSelector{
					sourceDeliveryReceiptRequest: sourceDeliveryReceiptRequest{
						EventID: input.EventID, GeneratedAt: input.GeneratedAt,
						// The protected selector has a closed three-key source
						// identity. The encoded catalog body keeps extensions.
						Source: canonical.Source{ID: input.Source.ID, Dataset: input.Source.Dataset, Revision: input.Source.Revision},
					},
					CreationLink: string(wrapper), CatalogInputBodySHA256: "sha256:" + lifecycleHash(body),
				},
				SenderCoverageSHA256: "sha256:" + lifecycleHash(append([]byte(creationLinkSenderDomain), coverageBytes...)),
				Framed:               len(frame.Items), Required: nRequired,
			}, nil
		}
		if len(frame.Items) == 0 {
			return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
		}
		// Capacity may drop a frame item, never the corresponding required bit.
		frame.Items = frame.Items[:len(frame.Items)-1]
	}
}

// marshalStatus has a distinct outer bound; it changes neither the legacy
// probe nor the exact body digest returned by prepareCreationLinkCatalog.
func (selector creationLinkCatalogSelector) marshalStatus() ([]byte, error) {
	// The legacy shape is only retained to verify and replay the exact
	// read-only status selector stored in an older journal. Neither missing
	// nor simultaneous aliases identify a reserved body.
	if !validDiscoveryDigest(selector.CatalogInputBodySHA256) ||
		(selector.CreationLink == "") == (selector.LegacyCreationLink == "") {
		return nil, errSourceProductLifecycleScope
	}
	body, err := json.Marshal(selector)
	if err != nil || len(body) > 72<<10 {
		return nil, errSourceProductLifecycleScope
	}
	return body, nil
}

type sourceCreationLinkAnchor struct {
	StatusSelectorJSON   string `json:"status_selector_json"`
	SenderCoverageSHA256 string `json:"sender_coverage_sha256"`
	// This local binding is not part of the WP carrier. Older reservations
	// without it may be read as evidence, never sent to the current destination.
	DestinationKey string `json:"destination_key,omitempty"`
}

func (anchor sourceCreationLinkAnchor) selector() (creationLinkCatalogSelector, bool) {
	var result creationLinkCatalogSelector
	if len(anchor.StatusSelectorJSON) > 72<<10 || json.Unmarshal([]byte(anchor.StatusSelectorJSON), &result) != nil {
		return result, false
	}
	encoded, err := result.marshalStatus()
	return result, err == nil && string(encoded) == anchor.StatusSelectorJSON
}

func (anchor sourceCreationLinkAnchor) frame(selector creationLinkCatalogSelector) (creationLinkCatalogFrame, bool) {
	var outer creationLinkCatalogWrapper
	var frame creationLinkCatalogFrame
	opaque := selector.opaque()
	wire := []byte(opaque)
	quoted, _ := json.Marshal(opaque)
	if len(wire) > 64<<10 || len(quoted) > 64<<10 || json.Unmarshal(wire, &outer) != nil || outer.Schema != "patris.product-creation-link.v1" {
		return frame, false
	}
	compactOuter, _ := json.Marshal(outer)
	raw, err := base64.StdEncoding.Strict().DecodeString(outer.FrameBase64)
	if err != nil || !bytes.Equal(compactOuter, wire) || outer.FrameSHA256 != lifecycleHash(raw) || json.Unmarshal(raw, &frame) != nil {
		return frame, false
	}
	compactFrame, _ := json.Marshal(frame)
	coverage, _ := json.Marshal(frame.Coverage)
	_, timeErr := time.Parse(time.RFC3339Nano, selector.GeneratedAt)
	return frame, bytes.Equal(compactFrame, raw) && frame.Schema == "patris.product-creation-link.frame.v1" &&
		frame.Catalog == (creationLinkCatalogTuple{selector.Source.ID, selector.Source.Dataset, selector.EventID, selector.Source.Revision, selector.GeneratedAt}) &&
		validDiscoveryDigest(selector.EventID) && validDiscoveryDigest(selector.Source.Revision) && timeErr == nil &&
		len(frame.Items) > 0 && len(frame.Items) <= creationLinkItemMax &&
		anchor.SenderCoverageSHA256 == "sha256:"+lifecycleHash(append([]byte(creationLinkSenderDomain), coverage...))
}

func validSourceCreationLinkAnchors(state sourceProductCreationsState) bool {
	if state.Schema != sourceProductCreationLinkSchema {
		return len(state.CatalogAnchors) == 0
	}
	if len(state.CatalogAnchors) > creationLinkCatalogRowsMax {
		return false
	}
	linked := make(map[string]bool)
	catalogs := make(map[string]bool, len(state.CatalogAnchors))
	for digest, anchor := range state.CatalogAnchors {
		selector, exact := anchor.selector()
		frame, valid := anchor.frame(selector)
		if !exact || !valid || !validDiscoveryDigest(digest) || digest != selector.CatalogInputBodySHA256 ||
			frame.Catalog.SourceID != state.SourceID || frame.Catalog.Dataset != state.Dataset || catalogs[selector.EventID] ||
			(anchor.DestinationKey != "" && !validDiscoveryDigest("sha256:"+anchor.DestinationKey)) {
			return false
		}
		catalogs[selector.EventID] = true
		for _, item := range frame.Items {
			row := state.Seen[item.ProductCode]
			if row == nil || row.CatalogAnchor != digest || linked[item.ProductCode] {
				return false
			}
			expected, _ := json.Marshal(sourceCreationLinkForRecord(item.ProductCode, row))
			encoded, _ := json.Marshal(item)
			if !bytes.Equal(expected, encoded) {
				return false
			}
			if row.NativeWitness != nil && !row.NativeWitness.valid(selector, item, row) {
				return false
			}
			linked[item.ProductCode] = true
		}
	}
	for code, row := range state.Seen {
		if row != nil && row.CatalogAnchor != "" && !linked[code] {
			return false
		}
	}
	return true
}

// reserveCreationLinkCatalog persists the original status selector once, in
// the same journal write as every linked event. It holds the existing outbox
// lock and only accepts a fresh, already-selected and durable active slot.
// No transport is installed by this reservation. A future adapter must use
// its returned bytes only under the same exclusive outbox attempt; a crash
// is reconciled through the retained selector, never by reselecting Latest.
func (outbox *sourceDeliveryOutbox) reserveCreationLinkCatalog() (preparedCreationLinkCatalog, error) {
	outbox.mu.Lock()
	defer outbox.mu.Unlock()
	return outbox.reserveCreationLinkCatalogLocked(outbox.server.Config())
}

func (outbox *sourceDeliveryOutbox) reserveCreationLinkCatalogLocked(cfg appconfig.Config) (preparedCreationLinkCatalog, error) {
	if outbox.state.Active == nil {
		return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
	}
	return outbox.reserveCreationLinkInputLocked(cfg, cfg.SendUpdates, outbox.state.Active.Event, sourceDeliveryEntryContract(outbox.state.Active), "")
}

func (outbox *sourceDeliveryOutbox) reserveCreationLinkInputLocked(cfg appconfig.Config, delivery updateout.Config, event updateout.Event, input *canonical.Envelope, expectedBodyHash string) (preparedCreationLinkCatalog, error) {
	active, journal := outbox.state.Active, outbox.productCreations
	if active == nil || active.Attempts != 0 || active.OutcomeUnknown || active.State != "pending" ||
		journal == nil || !cfg.SendUpdates.CaptureProductCreations || outbox.state.DestinationKey != sourceDeliveryDestinationKey(cfg) {
		return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
	}
	if input == nil {
		return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
	}
	for _, anchor := range journal.state.CatalogAnchors {
		old, exact := anchor.selector()
		if !exact || old.EventID == input.EventID {
			// Use the original status selector. Even an unframed ninth item
			// cannot rebind the same catalog identity to different wire bytes.
			return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
		}
	}
	prepared, err := prepareCreationLinkCatalog(delivery, event, journal.state)
	if err != nil {
		return preparedCreationLinkCatalog{}, err
	}
	if prepared.Framed == 0 || (expectedBodyHash != "" && expectedBodyHash != prepared.Selector.CatalogInputBodySHA256) ||
		prepared.Selector.EventID != input.EventID || prepared.Selector.GeneratedAt != input.GeneratedAt ||
		!prepared.Selector.Source.SameIdentity(input.Source) {
		return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
	}
	// This also verifies Active's prior persistence after a transient local
	// write failure. No reservation/body escapes any failing write.
	if err := outbox.persistLocked(); err != nil {
		return preparedCreationLinkCatalog{}, err
	}
	status, err := prepared.Selector.marshalStatus()
	if err != nil {
		return preparedCreationLinkCatalog{}, err
	}
	anchor := sourceCreationLinkAnchor{StatusSelectorJSON: string(status), SenderCoverageSHA256: prepared.SenderCoverageSHA256, DestinationKey: outbox.state.DestinationKey}
	frame, valid := anchor.frame(prepared.Selector)
	if !valid {
		return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
	}
	candidate := journal.state
	candidate.Seen = maps.Clone(candidate.Seen)
	candidate.CatalogAnchors = maps.Clone(candidate.CatalogAnchors)
	if candidate.CatalogAnchors == nil {
		candidate.CatalogAnchors = make(map[string]sourceCreationLinkAnchor)
	}
	digest := prepared.Selector.CatalogInputBodySHA256
	if _, exists := candidate.CatalogAnchors[digest]; exists {
		return preparedCreationLinkCatalog{}, errSourceProductLifecycleScope
	}
	candidate.CatalogAnchors[digest] = anchor
	for _, item := range frame.Items {
		row := *candidate.Seen[item.ProductCode]
		row.CatalogAnchor = digest
		candidate.Seen[item.ProductCode] = &row
	}
	if err := journal.persist(candidate); err != nil {
		return preparedCreationLinkCatalog{}, err
	}
	outbox.signalProductLifecycle()
	return prepared, nil
}
