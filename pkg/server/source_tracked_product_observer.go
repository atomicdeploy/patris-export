package server

import (
	"encoding/json"
	"maps"
	"slices"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

// Persist only the validated private display projection, never a current raw
// source row, costs, stock, owner data or speculative Woo data. Keep the
// native observation clock separately to recognize retry of a filesystem event.
type sourceTrackedObservation struct {
	SnapshotID     string `json:"snapshot_id"`
	SourceRevision string `json:"source_revision"`
	GeneratedAt    string `json:"generated_at"`
	RecordHash     string `json:"record_hash"`
	FactsJSON      string `json:"facts_json"`
	ObservedAt     string `json:"observed_at"`
}

func (o *sourceTrackedObservation) factsSHA() string {
	return "sha256:" + lifecycleHash([]byte(o.FactsJSON))
}

func (o *sourceTrackedObservation) valid() bool {
	at, e1 := time.Parse(time.RFC3339Nano, o.GeneratedAt)
	seen, e2 := time.Parse(time.RFC3339Nano, o.ObservedAt)
	if e1 != nil || e2 != nil || seen.After(at) || !validDiscoveryDigest(o.SnapshotID) ||
		!validDiscoveryDigest(o.SourceRevision) || !validDiscoveryDigest(o.RecordHash) || len(o.FactsJSON) > 4096 {
		return false
	}
	var p sourceCreationStreamProduct
	if json.Unmarshal([]byte(o.FactsJSON), &p) != nil ||
		(p.CategoryCode != "" && !validSourceCreationFactText(p.CategoryCode, 128)) ||
		(p.CategoryName != "" && (p.CategoryCode == "" || !validSourceCreationFactText(p.CategoryName, 256))) ||
		(p.Serial != "" && !validRecordedCreationSerial(p.Serial, "")) {
		return false
	}
	public, _ := json.Marshal(p.sourceCreationPublicFacts)
	if _, ok := decodeSourceCreationPublicFacts(string(public)); !ok {
		return false
	}
	canonical, _ := json.Marshal(p)
	return string(canonical) == o.FactsJSON
}

func trackedObservationAfter(a, b *sourceTrackedObservation) bool {
	ta, _ := time.Parse(time.RFC3339Nano, a.ObservedAt)
	tb, _ := time.Parse(time.RFC3339Nano, b.ObservedAt)
	return ta.After(tb)
}

// Called only by the maintained filesystem projection, under the same
// journal mutex. Startup/overflow seeds a floor silently; subsequent genuine
// observed changes can replace only an unreserved per-Code candidate.
func (j *sourceProductCreations) observeTrackedProducts(snapshot *canonical.Envelope, observedAt time.Time, allowUpdate bool) (bool, error) {
	if j.lifecycle == nil || j.lifecycle.stream == nil || !j.lifecycle.stream.trackUpdates {
		return false, nil
	}
	state := j.state
	if state.Stream == nil || !state.Stream.TelegramGranted || observedAt.IsZero() || snapshot.EventType != "snapshot" ||
		snapshot.Source.ID != state.SourceID || snapshot.Source.Dataset != state.Dataset || snapshot.InputMode != canonical.InputModePatrisInputs {
		return false, errSourceProductLifecycleScope
	}
	held := make(map[string]bool)
	for _, codes := range [][]string{snapshot.ExcludedCodes, snapshot.QuarantinedCodes} {
		for _, code := range codes {
			held[code] = true
		}
	}
	rows := make(map[string]*canonical.Product)
	for i := range snapshot.Products {
		p := &snapshot.Products[i]
		if !held[p.ProductCode] && state.Seen[p.ProductCode] != nil {
			rows[p.ProductCode] = p
		}
	}
	cats := indexFirstCaptureCategories(snapshot.Categories)
	changes := make(map[string]*sourceProductCreation)
	for code, record := range state.Seen {
		if record == nil || record.StreamSequence == 0 || record.Witness == nil || record.Delivery == nil {
			continue
		}
		before := record.TrackedObserved
		if before != nil {
			stamp := sourceTrackedObservation{ObservedAt: observedAt.UTC().Format(time.RFC3339Nano)}
			if !trackedObservationAfter(&stamp, before) {
				continue
			}
		}
		row := rows[code]
		if row == nil {
			if before != nil || record.TrackedQueued != nil {
				copy := *record
				copy.TrackedObserved, copy.TrackedQueued = nil, nil
				changes[code] = &copy
			}
			continue
		}
		facts, ok := sourceTrackedProductFacts(row, cats[row.CategoryCode])
		if !ok {
			continue
		}
		current := &sourceTrackedObservation{
			SnapshotID: snapshot.EventID, SourceRevision: snapshot.Source.Revision, GeneratedAt: snapshot.GeneratedAt,
			RecordHash: row.RecordHash, FactsJSON: facts, ObservedAt: observedAt.UTC().Format(time.RFC3339Nano),
		}
		if !current.valid() {
			return false, errSourceProductLifecycleScope
		}
		copy := *record
		copy.TrackedObserved = current
		changed := before != nil && (before.RecordHash != current.RecordHash || before.FactsJSON != current.FactsJSON)
		if !allowUpdate && changed && copy.TrackedQueued != nil && copy.TrackedQueued.FactsJSON != current.FactsJSON {
			// A later startup view cannot promote its unobserved drift or
			// leave a superseded, unreserved visible edit waiting.
			copy.TrackedQueued = nil
		}
		if allowUpdate && changed {
			// A raw-only change after a silent startup floor must not reveal
			// an older, never-dispatched visible difference as a new edit.
			if before.FactsJSON != current.FactsJSON || record.TrackedQueued != nil {
				copy.TrackedQueued = current
			} else {
				headSHA, err := trackedLatestFactsSHA(state, code, record)
				if err != nil {
					return false, err
				}
				if current.factsSHA() == headSHA {
					copy.TrackedQueued = current
				}
			}
		}
		changes[code] = &copy
	}
	if len(changes) == 0 {
		return false, nil
	}
	state.Seen = maps.Clone(state.Seen)
	maps.Copy(state.Seen, changes)
	next, err := reserveNextObservedTrackedRevision(state)
	if err != nil {
		return false, err
	}
	wake := next.TrackedPending != j.state.TrackedPending
	return wake, j.persist(next)
}

func trackedLatestFactsSHA(state sourceProductCreationsState, code string, record *sourceProductCreation) (string, error) {
	if p := state.TrackedPending; p != nil && p.Revision.Code == code {
		return p.Revision.Current.FactsSHA, nil
	}
	if record.TrackedHead != nil {
		return record.TrackedHead.FactsSHA, nil
	}
	head, err := sourceTrackedProductFirstHead(code, record)
	return head.FactsSHA, err
}

func reserveNextObservedTrackedRevision(state sourceProductCreationsState) (sourceProductCreationsState, error) {
	if state.TrackedPending != nil || state.Stream == nil || !state.Stream.TelegramGranted {
		return state, nil
	}
	// Lexical order breaks ties; an active product cannot starve the oldest
	// deferred product, even across a process restart or unrelated creation.
	codes := make([]string, 0)
	for code, record := range state.Seen {
		if record != nil && record.TrackedQueued != nil && record.StreamSequence <= state.Stream.Acked {
			codes = append(codes, code)
		}
	}
	slices.SortFunc(codes, func(a, b string) int {
		x, y := state.Seen[a].TrackedQueued, state.Seen[b].TrackedQueued
		if trackedObservationAfter(x, y) {
			return 1
		}
		if trackedObservationAfter(y, x) {
			return -1
		}
		if a < b {
			return -1
		}
		if a > b {
			return 1
		}
		return 0
	})
	if len(codes) != 0 {
		state.Seen = maps.Clone(state.Seen)
	}
	for _, code := range codes {
		record := *state.Seen[code]
		var prior *sourceTrackedProductRevisionHead
		if record.TrackedHead != nil {
			prior = &record.TrackedHead.sourceTrackedProductRevisionHead
		}
		event, err := trackedRevisionFromObservation(state, code, prior, *record.TrackedQueued)
		if err != nil {
			return state, err
		}
		record.TrackedQueued = nil
		state.Seen[code] = &record
		if event == nil {
			continue
		}
		stream := *state.Stream
		if stream.Tail == ^uint64(0) {
			return state, errSourceProductLifecycleScope
		}
		stream.Tail++
		frame, err := sourceTrackedProductUpdateFrameBytes(stream.Tail, event)
		if err != nil || len(frame) > 32<<10 {
			return state, errSourceProductLifecycleScope
		}
		state.Stream = &stream
		state.TrackedPending = &sourceTrackedProductPending{stream.Tail, *event, frame}
		break
	}
	return state, nil
}
