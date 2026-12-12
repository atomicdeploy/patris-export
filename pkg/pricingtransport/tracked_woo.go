package pricingtransport

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"strings"
	"unicode/utf8"
)

const trackedWooStageCommand = "digitalogic_stage_patris_tracked_woo"
const trackedWooStatusCommand = "digitalogic_get_patris_tracked_woo_status"
const trackedWooCandidateDomain = "digitalogic.tracked-woo-notice.v1"
const trackedWooSealSchema = "patris.tracked-woo-crosswalk-admission.v1"
const trackedWooPayloadSchema = "patris.tracked-woo-crosswalk.v1"
const TrackedWooCustodySchema = "digitalogic.patris-tracked-woo-custody.v1"
const MaxTrackedWooSealBytes = 8192

// TrackedWooIdentity pins the exact candidate and sealed outer JSON bytes.
// The catalog event ID keeps its sha256: prefix in the key derivation.
type TrackedWooIdentity struct {
	CandidateID    string `json:"candidate_id"`
	UpdateEventID  string `json:"update_event_id"`
	CatalogEventID string `json:"catalog_event_id"`
	CrosswalkSHA   string `json:"crosswalk_sha256"`
}

type TrackedWooCustody struct {
	Schema string `json:"schema"`
	State  string `json:"state"`
	TrackedWooIdentity
}

func bareTrackedWooHash(v string) bool {
	if len(v) != 64 {
		return false
	}
	for _, c := range v {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func shaTrackedWoo(raw []byte) string {
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}

func trackedWooCandidateID(update, catalog string) string {
	return shaTrackedWoo([]byte(trackedWooCandidateDomain + "\x00" + update + "\x00" + catalog))
}

func (i TrackedWooIdentity) Valid() bool {
	catalogHash, ok := strings.CutPrefix(i.CatalogEventID, "sha256:")
	return ok && bareTrackedWooHash(catalogHash) && bareTrackedWooHash(i.UpdateEventID) &&
		bareTrackedWooHash(i.CrosswalkSHA) && i.CandidateID == trackedWooCandidateID(i.UpdateEventID, i.CatalogEventID)
}

// trackedObject rejects trailing data, duplicate keys (including escaped
// aliases of the same key), and non-object input before exact field checks.
func trackedObject(raw []byte) map[string]json.RawMessage {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	fields := make(map[string]json.RawMessage)
	for decoder.More() {
		tok, err := decoder.Token()
		if err != nil {
			return nil
		}
		key, ok := tok.(string)
		if !ok || fields[key] != nil {
			return nil
		}
		var raw json.RawMessage
		if decoder.Decode(&raw) != nil {
			return nil
		}
		fields[key] = raw
	}
	if tok, err := decoder.Token(); err != nil || tok != json.Delim('}') || decoder.Decode(new(any)) != io.EOF {
		return nil
	}
	return fields
}

func trackedString(m map[string]json.RawMessage, field string) string {
	var out string
	if json.Unmarshal(m[field], &out) != nil {
		return ""
	}
	return out
}

// TrackedWooIdentityForSeal derives identities from, and hashes, the exact
// outgoing outer JSON. This does not re-sign or serialize the envelope; WP
// separately authenticates the seal and reads its native committed row.
func TrackedWooIdentityForSeal(raw []byte) (TrackedWooIdentity, error) {
	bad := &Error{Code: "invalid_tracked_woo_seal"}
	if len(raw) == 0 || len(raw) > MaxTrackedWooSealBytes || !utf8.Valid(raw) {
		return TrackedWooIdentity{}, bad
	}
	wrapper := trackedObject(raw)
	if len(wrapper) != 3 || trackedString(wrapper, "schema") != trackedWooSealSchema ||
		!bareTrackedWooHash(trackedString(wrapper, "hmac_sha256")) {
		return TrackedWooIdentity{}, bad
	}
	encoded := trackedString(wrapper, "payload_base64")
	payload, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || !utf8.Valid(payload) || base64.StdEncoding.EncodeToString(payload) != encoded {
		return TrackedWooIdentity{}, bad
	}
	fields := trackedObject(payload)
	if trackedString(fields, "schema") != trackedWooPayloadSchema {
		return TrackedWooIdentity{}, bad
	}
	update := trackedString(trackedObject(fields["update"]), "event_id")
	catalog := trackedString(trackedObject(fields["catalog"]), "event_id")
	identity := TrackedWooIdentity{trackedWooCandidateID(update, catalog), update, catalog, shaTrackedWoo(raw)}
	if !identity.Valid() {
		return TrackedWooIdentity{}, bad
	}
	return identity, nil
}

// ValidateTrackedWooCustody grants only durable intake/recovery, never a
// notification effect. Reuse this guard when persisting a transport result.
func ValidateTrackedWooCustody(receipt TrackedWooCustody, expected TrackedWooIdentity, stage bool) bool {
	if !expected.Valid() || receipt.TrackedWooIdentity != expected || receipt.Schema != TrackedWooCustodySchema {
		return false
	}
	if stage {
		return receipt.State == "queued" || receipt.State == "duplicate"
	}
	return receipt.State == "recorded" || receipt.State == "not_found"
}

func decodeTrackedWooCustody(raw []byte, expected TrackedWooIdentity, stage bool) (TrackedWooCustody, error) {
	fields := trackedObject(raw)
	r := TrackedWooCustody{Schema: trackedString(fields, "schema"), State: trackedString(fields, "state"),
		TrackedWooIdentity: TrackedWooIdentity{
			CandidateID: trackedString(fields, "candidate_id"), UpdateEventID: trackedString(fields, "update_event_id"),
			CatalogEventID: trackedString(fields, "catalog_event_id"), CrosswalkSHA: trackedString(fields, "crosswalk_sha256"),
		}}
	if len(fields) != 6 || !ValidateTrackedWooCustody(r, expected, stage) {
		return TrackedWooCustody{}, &Error{Code: "tracked_woo_receipt_invalid", OutcomeUnknown: stage}
	}
	return r, nil
}

// StageTrackedWoo is the only tracked Woo write verb. data.json contains the
// exact original JSON bytes, without adding or removing a newline,
// re-marshalling or fallback.
func (c *Client) StageTrackedWoo(ctx context.Context, exactSeal []byte) (TrackedWooCustody, error) {
	identity, err := TrackedWooIdentityForSeal(exactSeal)
	if err != nil {
		return TrackedWooCustody{}, err
	}
	data, err := c.call(ctx, trackedWooStageCommand, struct {
		JSON string `json:"json"`
	}{string(exactSeal)}, true)
	if err != nil {
		return TrackedWooCustody{}, err
	}
	return decodeTrackedWooCustody(data, identity, true)
}

// TrackedWooStatus is a separate read-only command using the exact hash
// selector. Even an authoritative not_found is not permission to stage again.
func (c *Client) TrackedWooStatus(ctx context.Context, identity TrackedWooIdentity) (TrackedWooCustody, error) {
	if !identity.Valid() {
		return TrackedWooCustody{}, &Error{Code: "invalid_tracked_woo_selector"}
	}
	data, err := c.call(ctx, trackedWooStatusCommand, identity, false)
	if err != nil {
		return TrackedWooCustody{}, err
	}
	return decodeTrackedWooCustody(data, identity, false)
}
