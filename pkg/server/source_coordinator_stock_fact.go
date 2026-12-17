package server

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
)

const coordinatorNeutralStockDomain = "digitalogic.patris-stock-fact.v1"

type coordinatorNeutralStockFact struct {
	Purpose     string `json:"purpose"`
	Source      string `json:"source_id"`
	Dataset     string `json:"dataset"`
	Event       string `json:"source_event"`
	Revision    string `json:"source_revision"`
	Product     string `json:"product_code"`
	RecordHash  string `json:"record_hash"`
	Quantity    int64  `json:"quantity"`
	GeneratedAt int64  `json:"generated_at"`
}
type coordinatorNeutralProof struct {
	Payload   string `json:"source_payload_base64"`
	Signature string `json:"source_signature_base64"`
}

func openCoordinatorStockFactSigner(path, pinned string, ack ed25519.PublicKey) (ed25519.PrivateKey, error) {
	want, e := base64.RawURLEncoding.Strict().DecodeString(pinned)
	if e != nil || len(want) != ed25519.PublicKeySize || !filepath.IsAbs(path) || filepath.Clean(path) != path || !nativePDFLocalVolume(path) ||
		!nativePDFDirectDirectory(filepath.Dir(path)) || !nativePDFPrivate(filepath.Dir(path), true) || !nativePDFPrivate(path, false) {
		return nil, errCoordinatorProducer
	}
	resolved, e := filepath.EvalSymlinks(path)
	if e != nil || !strings.EqualFold(resolved, path) {
		return nil, errCoordinatorProducer
	}
	b, e := coordinatorReadBoundedFile(path, 128)
	if e != nil {
		return nil, errCoordinatorProducer
	}
	defer clear(b)
	seed, e := base64.RawURLEncoding.Strict().DecodeString(strings.TrimSpace(string(b)))
	if e != nil || len(seed) != ed25519.SeedSize {
		return nil, errCoordinatorProducer
	}
	defer clear(seed)
	key := ed25519.NewKeyFromSeed(seed)
	if bytes.Equal(want, ack) || !bytes.Equal(key.Public().(ed25519.PublicKey), want) {
		clear(key)
		return nil, errCoordinatorProducer
	}
	return key, nil
}

// These proofs describe source facts only. No destination identifier,
// generation, inventory-reservation adjustment or result is in this schema.
func encodeCoordinatorProducerBody(delta *canonical.Envelope, signer ed25519.PrivateKey) ([]byte, error) {
	body, e := json.Marshal(delta)
	if e != nil || len(signer) == 0 {
		return body, e
	}
	if len(signer) != ed25519.PrivateKeySize || delta == nil || delta.EventType != "update" || delta.InputMode != canonical.InputModePatrisInputs ||
		!validDiscoveryDigest(delta.EventID) || !validDiscoveryDigest(delta.Source.Revision) {
		return nil, errCoordinatorProducer
	}
	generated, e := time.Parse(time.RFC3339Nano, delta.GeneratedAt)
	if e != nil || generated.Unix() <= 0 {
		return nil, errCoordinatorProducer
	}
	var facts []coordinatorNeutralProof
	for _, row := range delta.Products {
		if row.TotalStock == nil {
			continue
		}
		decimal, e := json.Marshal(*row.TotalStock)
		if e != nil {
			return nil, errCoordinatorProducer
		}
		quantity, e := strconv.ParseInt(string(decimal), 10, 64)
		if e != nil || quantity < 0 {
			continue
		} // fractional and negative source stock remain ordinary custody only
		if !coordinatorSourceSKU.MatchString(row.ProductCode) || !validDiscoveryDigest(row.RecordHash) {
			return nil, errCoordinatorProducer
		}
		fact := coordinatorNeutralStockFact{coordinatorNeutralStockDomain, delta.Source.ID, delta.Source.Dataset, delta.EventID,
			delta.Source.Revision, row.ProductCode, row.RecordHash, quantity, generated.Unix()}
		encoded, e := json.Marshal(fact)
		if e != nil {
			return nil, e
		}
		signed := ed25519.Sign(signer, coordinatorSignedMessage(coordinatorNeutralStockDomain, encoded))
		facts = append(facts, coordinatorNeutralProof{base64.RawURLEncoding.EncodeToString(encoded), base64.RawURLEncoding.EncodeToString(signed)})
	}
	if len(facts) == 0 {
		return body, nil
	}
	rawFacts, e := json.Marshal(facts)
	if e != nil {
		return nil, e
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return nil, errCoordinatorProducer
	}
	if _, exists := fields["stock_facts"]; exists {
		return nil, errCoordinatorProducer
	}
	fields["stock_facts"] = rawFacts
	return json.Marshal(fields)
}
