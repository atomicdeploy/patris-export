package server

import (
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recorddiff"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const sourceCreationContinuationSchema = "patris.product-creation-continuation.v1"
const sourceCreationContinuationMaxBytes = 4 << 20

// The reservation preserves both the unchanged observed full input (existing
// outbox slot) and its later, transport-only full identity. Every partial input
// changes just its listed products, working from the receiver's committed raw
// source projection, not its repriced Woo projection. No transport is installed
// by this planner.
type sourceCreationContinuation struct {
	Schema          string                           `json:"schema"`
	Prior           sourceDeliveryContractIdentity   `json:"prior"`
	Original        sourceDeliveryContractIdentity   `json:"original"`
	Parts           []sourceCreationContinuationPart `json:"parts"`
	Final           sourceDeliveryContractIdentity   `json:"final"`
	Cursor          int                              `json:"cursor"`
	FinalBodySHA256 string                           `json:"final_body_sha256"`
	EditHolds       []sourceCreationEditHold         `json:"edit_holds,omitempty"`
}

type sourceCreationContinuationPart struct {
	Input            *canonical.Envelope               `json:"input"`
	LinkedBodySHA256 string                            `json:"linked_body_sha256"`
	OriginalEvents   []sourceCreationContinuationEvent `json:"original_events"`
}

type sourceCreationContinuationEvent struct {
	Code       string `json:"code"`
	RecordHash string `json:"record_hash"`
	ID         string `json:"event_id"`
	SHA256     string `json:"event_sha256"`
}

func continuationIdentity(input *canonical.Envelope) sourceDeliveryContractIdentity {
	return sourceDeliveryContractIdentity{EventID: input.EventID, GeneratedAt: input.GeneratedAt,
		Source: canonical.Source{ID: input.Source.ID, Dataset: input.Source.Dataset, Revision: input.Source.Revision}}
}

func continuationTime(identity sourceDeliveryContractIdentity) (time.Time, bool) {
	observed, err := time.Parse(time.RFC3339Nano, identity.GeneratedAt)
	return observed, err == nil && !observed.IsZero() && validDiscoveryDigest(identity.EventID) && validDiscoveryDigest(identity.Source.Revision)
}

func (plan *sourceCreationContinuation) valid(original *canonical.Envelope) bool {
	if plan == nil || original == nil || plan.Schema != sourceCreationContinuationSchema || plan.Original != continuationIdentity(original) ||
		(len(plan.Parts) == 0 && len(plan.EditHolds) == 0) || len(plan.Parts) > creationLinkCatalogRowsMax || plan.Cursor < 0 || plan.Cursor > len(plan.Parts) ||
		plan.Prior.Source.ID != original.Source.ID || plan.Prior.Source.Dataset != original.Source.Dataset {
		return false
	}
	raw, err := json.Marshal(plan)
	prev, priorOK := continuationTime(plan.Prior)
	observed, observedOK := continuationTime(plan.Original)
	end, finalOK := continuationTime(plan.Final)
	if err != nil || len(raw) > sourceCreationContinuationMaxBytes || !priorOK || !observedOK || !finalOK || !end.After(observed) || !validDiscoveryDigest(plan.FinalBodySHA256) {
		return false
	}
	final, err := plan.finalProjection(original, end)
	if err != nil || continuationIdentity(final) != plan.Final {
		return false
	}
	products := make(map[string]string, len(final.Products))
	for _, row := range final.Products {
		products[row.ProductCode] = row.RecordHash
	}
	lastCode := ""
	for _, part := range plan.Parts {
		input := part.Input
		if input == nil || input.Schema != canonical.ContractName || input.EventType != "update" || input.Source.ID != original.Source.ID || input.Source.Dataset != original.Source.Dataset ||
			len(input.Products) == 0 || len(input.Products) > creationLinkItemMax || len(input.Products) != len(part.OriginalEvents) ||
			len(input.DeletedCodes) != 0 || !validDiscoveryDigest(part.LinkedBodySHA256) {
			return false
		}
		at, ok := continuationTime(continuationIdentity(input))
		if !ok || at.Before(observed) || !at.After(prev) || !at.Before(end) {
			return false
		}
		prev = at
		for i, row := range input.Products {
			event := part.OriginalEvents[i]
			if row.ProductCode <= lastCode || row.ProductCode != event.Code || row.RecordHash != event.RecordHash || row.RecordHash != products[event.Code] ||
				event.ID != sourceProductCreationID(input.Source.ID, input.Source.Dataset, event.Code) || !validDiscoveryDigest("sha256:"+event.SHA256) {
				return false
			}
			lastCode = row.ProductCode
		}
	}
	return true
}

func (plan *sourceCreationContinuation) finalProjection(original *canonical.Envelope, end time.Time) (*canonical.Envelope, error) {
	target := original
	if len(plan.EditHolds) != 0 {
		codes := make([]string, len(plan.EditHolds))
		hashes := make(map[string]string, len(original.Products))
		for _, row := range original.Products {
			hashes[row.ProductCode] = row.RecordHash
		}
		for i, hold := range plan.EditHolds {
			if !validLifecycleText(hold.Code) || (i != 0 && codes[i-1] >= hold.Code) || !validDiscoveryDigest(hold.FirstRowHash) ||
				hold.EventID != sourceProductCreationID(original.Source.ID, original.Source.Dataset, hold.Code) ||
				hold.LatestRowHash != hashes[hold.Code] || hold.LatestRowHash == hold.FirstRowHash ||
				(hold.LatestRowHash == "" && hold.Condition != "not_in_latest_product_rows") || (hold.LatestRowHash != "" && hold.Condition != "edited_before_anchor") {
				return nil, errSourceProductLifecycleScope
			}
			codes[i] = hold.Code
		}
		var err error
		target, err = canonical.QuarantineSnapshotProducts(original, codes)
		if err != nil {
			return nil, err
		}
	}
	return canonical.RetimeSnapshot(target, end)
}

// reserveCreationContinuationLocked seals a plan before network effects. The
// prior raw source snapshot is mandatory and must match a positive receipt;
// a guessed or repriced Woo state cannot supply cumulative revision inputs.
// The caller first proves authoritative current high water. It may supply a
// newer genuine full observation to supersede only an unattempted active input.
func (outbox *sourceDeliveryOutbox) reserveCreationContinuationLocked(cfg appconfig.Config, receipt sourceDeliveryReceiptProbe) (*sourceCreationContinuation, error) {
	return outbox.reserveCreationContinuationInputLocked(cfg, receipt, outbox.state.Active)
}

func (outbox *sourceDeliveryOutbox) reserveCreationContinuationInputLocked(cfg appconfig.Config, receipt sourceDeliveryReceiptProbe, observed *sourceDeliveryOutboxEntry) (*sourceCreationContinuation, error) {
	active, journal := outbox.state.Active, outbox.productCreations
	if active == nil || observed == nil || (observed != active && observed != outbox.state.Latest) || journal == nil || journal.lifecycle == nil || journal.lifecycle.native == nil || active.CreationContinuation != nil ||
		active.Attempts != 0 || active.OutcomeUnknown || active.State != "pending" || outbox.state.DestinationKey != sourceDeliveryDestinationKey(cfg) ||
		receipt.Status != sourceDeliveryReceiptApplied || receipt.PendingProducts != 0 || receipt.DeferredProducts != 0 {
		return nil, errSourceProductLifecycleScope
	}
	prior, valid := journal.state.NativeHead.snapshot()
	if !valid {
		return nil, errSourceProductLifecycleScope
	}
	priorInput := journal.state.NativeHead.Input
	if validateSourceDeliveryReceiptProbe(receipt, &canonical.Envelope{EventID: priorInput.EventID, GeneratedAt: priorInput.GeneratedAt, Source: priorInput.Source}) != nil {
		return nil, errSourceProductLifecycleScope
	}
	original := observed.Event.SnapshotContract
	selected := sourceDeliveryEntryContract(observed)
	if selected == nil || original == nil || selected.GeneratedAt != original.GeneratedAt || !selected.Source.SameIdentity(original.Source) {
		return nil, errSourceProductLifecycleScope
	}
	plan, err := prepareCreationContinuation(cfg.SendUpdates, priorInput, prior, original, journal.state)
	if err != nil {
		return nil, err
	}
	previous := outbox.state
	candidate := *observed
	candidate.ProtectedCreationLink, candidate.CreationContinuation = true, plan
	outbox.state.Active = &candidate
	if observed != active {
		outbox.state.Latest = nil
	}
	if err := outbox.persistLocked(); err != nil {
		outbox.state = previous
		return nil, err
	}
	return plan, nil
}

func prepareCreationContinuation(delivery updateout.Config, priorInput sourceDeliveryContractIdentity, prior, original *canonical.Envelope, journal sourceProductCreationsState) (*sourceCreationContinuation, error) {
	if canonical.ValidateEnvelopeIdentity(prior) != nil || canonical.ValidateEnvelopeIdentity(original) != nil ||
		!priorInput.Source.SameIdentity(prior.Source) || priorInput.GeneratedAt != prior.GeneratedAt ||
		prior.Source.ID != original.Source.ID || prior.Source.Dataset != original.Source.Dataset || prior.InputMode != original.InputMode ||
		prior.LocalCurrency != original.LocalCurrency || prior.FormulaID != original.FormulaID ||
		journal.Schema != sourceProductCreationLinkSchema || journal.SourceID != original.Source.ID || journal.Dataset != original.Source.Dataset || !validSourceProductCreations(journal) {
		return nil, errSourceProductLifecycleScope
	}
	plan := &sourceCreationContinuation{Schema: sourceCreationContinuationSchema, Prior: priorInput, Original: continuationIdentity(original)}
	target := original
	if unanchoredEditsPossible(journal, original) {
		projection, err := prepareUnanchoredCreationProjection(journal, original)
		if err != nil {
			return nil, err
		}
		target, plan.EditHolds = projection.Snapshot, projection.Holds
	}
	prev, _ := continuationTime(plan.Prior)
	at, _ := continuationTime(plan.Original)
	if !at.After(prev) {
		return nil, errSourceProductLifecycleScope
	}
	cumulative := make(map[string]canonical.Product, len(original.Products))
	for _, row := range prior.Products {
		cumulative[row.ProductCode] = row
	}
	var pending []canonical.Product
	for _, row := range target.Products {
		record, known := journal.Seen[row.ProductCode]
		if !known {
			return nil, errSourceProductLifecycleScope
		}
		if record == nil || record.NativeWitness.catalogCommitted() {
			continue
		}
		_, existed := cumulative[row.ProductCode]
		if existed || slices.Contains(prior.QuarantinedCodes, row.ProductCode) || slices.Contains(prior.ExcludedCodes, row.ProductCode) || record.Witness == nil ||
			record.Witness.RecordHash != row.RecordHash || record.CatalogAnchor != "" || record.Delivery == nil ||
			record.Delivery.State != "pending" || record.Delivery.Admissions != 0 {
			return nil, errSourceProductLifecycleScope
		}
		captured, err := time.Parse(time.RFC3339Nano, record.Witness.GeneratedAt)
		if err != nil || captured.After(at) {
			return nil, errSourceProductLifecycleScope
		}
		pending = append(pending, row)
	}
	if (len(pending) == 0 && len(plan.EditHolds) == 0) || len(pending) > creationLinkCatalogRowsMax {
		return nil, errSourceProductLifecycleScope
	}
	currentCategories := make(map[string]canonical.Category, len(original.Categories))
	targetCategories := make(map[string]canonical.Category, len(original.Categories))
	for _, row := range prior.Categories {
		currentCategories[row.CategoryCode] = row
	}
	for _, row := range original.Categories {
		targetCategories[row.CategoryCode] = row
	}
	// This local override never changes the configured ordinary delivery mode.
	delivery.Mode = "changes"
	partBytes := 0
	for len(pending) != 0 {
		n := min(creationLinkItemMax, len(pending))
		var part sourceCreationContinuationPart
		var nextCategories map[string]canonical.Category
		var nextProducts map[string]canonical.Product
		for n > 0 {
			nextCategories, nextProducts = maps.Clone(currentCategories), maps.Clone(cumulative)
			rows, identities := make([]map[string]any, 0, n), make([]sourceCreationContinuationEvent, 0, n)
			for _, row := range pending[:n] {
				if !continuationAddCategory(row.CategoryCode, nextCategories, targetCategories, 0) {
					return nil, errSourceProductLifecycleScope
				}
				nextProducts[row.ProductCode] = row
				rows = append(rows, map[string]any{"product_code": row.ProductCode})
				event := journal.Seen[row.ProductCode]
				identities = append(identities, sourceCreationContinuationEvent{row.ProductCode, row.RecordHash, event.EventID, event.Delivery.EventSHA256})
			}
			projected := canonical.NewCatalogEnvelope(slices.Collect(maps.Values(nextProducts)), slices.Collect(maps.Values(nextCategories)), prior.ExcludedCodes,
				original.Source.Dataset, original.Source.ID, at, prior.QuarantinedCodes...)
			if err := canonical.ValidateEnvelopeIdentity(projected); err != nil {
				return nil, errSourceProductLifecycleScope
			}
			projected.InputMode, projected.LocalCurrency, projected.FormulaID = original.InputMode, original.LocalCurrency, original.FormulaID
			projected.Source.Extensions = original.Source.Extensions
			delta := canonical.ChangeEnvelope(projected, &recorddiff.ChangeSet{KeyField: "product_code", Added: rows})
			encoded, err := prepareCreationLinkCatalog(delivery, updateout.Event{Type: "update", Contract: delta}, journal)
			if err != nil {
				return nil, err
			}
			if encoded.Required == n && encoded.Framed == n {
				part = sourceCreationContinuationPart{delta, encoded.Selector.CatalogInputBodySHA256, identities}
				break
			}
			n--
		}
		if n == 0 {
			return nil, errSourceProductLifecycleScope
		}
		encoded, err := json.Marshal(part)
		if err != nil || len(encoded) > sourceCreationContinuationMaxBytes-partBytes {
			return nil, errSourceProductLifecycleScope
		}
		partBytes += len(encoded)
		currentCategories, cumulative = nextCategories, nextProducts
		plan.Parts = append(plan.Parts, part)
		pending = pending[n:]
		at = at.Add(time.Nanosecond)
	}
	if len(plan.Parts) == 0 {
		at = at.Add(time.Nanosecond)
	}
	final, err := canonical.RetimeSnapshot(target, at)
	if err != nil {
		return nil, err
	}
	plan.Final = continuationIdentity(final)
	finalBytes, err := updateout.EncodeProductSync(delivery, updateout.Event{Type: "initial", Contract: final})
	if err != nil {
		return nil, err
	}
	plan.FinalBodySHA256 = "sha256:" + lifecycleHash(finalBytes)
	if !plan.valid(original) {
		return nil, errSourceProductLifecycleScope
	}
	return plan, nil
}

func continuationAddCategory(code string, current, target map[string]canonical.Category, depth int) bool {
	if code == "" {
		return true
	}
	if depth > len(target) {
		return false
	}
	if _, exists := current[code]; exists {
		return true
	}
	category, exists := target[code]
	if !exists || !continuationAddCategory(category.ParentCode, current, target, depth+1) {
		return false
	}
	// Existing category records are never replaced during the partial stage.
	if category.ParentCode != "" && current[category.ParentCode].Depth+1 != category.Depth {
		return false
	}
	current[code] = category
	return true
}
