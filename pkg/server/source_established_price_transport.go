package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const (
	establishedEnrollmentPurpose = "digitalogic.patris-established-owner-enrollment.v1"
	establishedReceiptPurpose    = "digitalogic.patris-established-owner-receipt.v1"
	establishedEndpointPath      = "/wp-json/digitalogic/v1/product-sync/established-update"
	establishedEnrollmentLimit   = 65536
)

type establishedPriceSigned struct {
	Payload   string `json:"payload_base64"`
	Signature string `json:"signature_base64"`
}
type establishedPriceEnrollment struct {
	Purpose     string                          `json:"purpose"`
	Origin      string                          `json:"origin"`
	Destination string                          `json:"destination"`
	SourceID    string                          `json:"source_id"`
	Dataset     string                          `json:"dataset"`
	Generation  string                          `json:"owner_generation"`
	NotBefore   time.Time                       `json:"not_before"`
	ExpiresAt   time.Time                       `json:"expires_at"`
	Heads       map[string]establishedPriceHead `json:"heads"`
}
type establishedPriceWireReceipt struct {
	Purpose    string `json:"purpose"`
	State      string `json:"state"`
	Origin     string `json:"origin"`
	Generation string `json:"owner_generation"`
	RequestID  string `json:"request_id"`
	Code       string `json:"owner_code"`
	WooID      int64  `json:"woo_id"`
	Sequence   uint64 `json:"source_sequence"`
	InputHash  string `json:"input_hash"`
	EffectHash string `json:"effect_hash"`
}
type establishedPriceHTTP struct {
	sourceKey ed25519.PrivateKey
	base      string
	key       ed25519.PublicKey
	scope     establishedPriceEnrollment
	cfg       func() appconfig.Config
	client    *http.Client
	now       func() time.Time
}

func establishedJSON(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(v) != nil || d.Decode(new(any)) != io.EOF {
		return errEstablishedPrice
	}
	return nil
}
func establishedSignedOpen(raw []byte, key ed25519.PublicKey, purpose string, result any) error {
	if len(key) != ed25519.PublicKeySize || len(raw) > establishedEnrollmentLimit {
		return errEstablishedPrice
	}
	var env establishedPriceSigned
	if establishedJSON(raw, &env) != nil {
		return errEstablishedPrice
	}
	body, e := base64.RawURLEncoding.Strict().DecodeString(env.Payload)
	sig, se := base64.RawURLEncoding.Strict().DecodeString(env.Signature)
	if e != nil || se != nil || !ed25519.Verify(key, append([]byte(purpose+"\x00"), body...), sig) {
		return errEstablishedPrice
	}
	return establishedJSON(body, result)
}
func establishedHeadQualified(sku string, h establishedPriceHead, e establishedPriceEnrollment) bool {
	o := h.Owner
	return establishedSKU.MatchString(sku) && o.Code == sku && o.WooID > 0 && o.SourceID == e.SourceID && o.Dataset == e.Dataset && o.Generation == e.Generation && o.Sequence < uint64(1<<63-1) && bareEstablishedPriceHash.MatchString(o.RecordHash)
}
func establishedReadFile(path string, limit int64) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errEstablishedPrice
	}
	before, e := os.Lstat(path)
	if e != nil || !before.Mode().IsRegular() || before.Size() > limit {
		return nil, errEstablishedPrice
	}
	f, e := os.Open(path)
	if e != nil {
		return nil, errEstablishedPrice
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !os.SameFile(before, st) {
		return nil, errEstablishedPrice
	}
	b, e := io.ReadAll(io.LimitReader(f, limit+1))
	if e != nil || int64(len(b)) > limit {
		return nil, errEstablishedPrice
	}
	return b, nil
}
func establishedPriceOrigin(cfg appconfig.Config) (string, error) {
	d := updateout.Normalize(cfg.SendUpdates)
	b := pricingcatalog.Normalize(cfg.Canonical.Pricing)
	u, e := url.Parse(d.URL)
	v, ve := url.Parse(b.Digitalogic.BaseURL)
	if e != nil || ve != nil || !protectedCreationLinkHTTPS(u) || !protectedCreationLinkHTTPS(v) ||
		commandOrigin(u) != commandOrigin(v) || !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/patris/product-sync") ||
		!d.Enabled || !creationLinkEnabled(d) || !d.RequireContract || d.AllowRaw || !cfg.Canonical.Enabled || !cfg.Server.Watch || cfg.Database.Raw || cfg.Convert.Raw ||
		b.Mode != pricingcatalog.ModeDigitalogic || sourceDeliveryDestinationKey(cfg) == "" {
		return "", errEstablishedPrice
	}
	return u.Scheme + "://" + u.Host, nil
}
func openEstablishedPriceLane(outboxPath string, cfg func() appconfig.Config, now func() time.Time) (*establishedPriceLane, error) {
	path := strings.TrimSpace(os.Getenv("PATRIS_ESTABLISHED_PRICE_ENROLLMENT"))
	pin := strings.TrimSpace(os.Getenv("PATRIS_ESTABLISHED_PRICE_OWNER_PUBLIC_KEY"))
	if path == "" && pin == "" {
		return nil, nil
	}
	key, e := base64.RawURLEncoding.Strict().DecodeString(pin)
	if e != nil || len(key) != ed25519.PublicKeySize || !filepath.IsAbs(outboxPath) {
		return nil, errEstablishedPrice
	}
	raw, e := establishedReadFile(path, establishedEnrollmentLimit)
	if e != nil {
		return nil, e
	}
	var proof establishedPriceEnrollment
	if establishedSignedOpen(raw, key, establishedEnrollmentPurpose, &proof) != nil {
		return nil, errEstablishedPrice
	}
	initialCfg := cfg()
	origin, e := establishedPriceOrigin(initialCfg)
	l := updateout.Normalize(initialCfg.SendUpdates).CreationLink
	at := now()
	if e != nil || l == nil || proof.Purpose != establishedEnrollmentPurpose || proof.Origin != origin || proof.Destination != sourceDeliveryDestinationKey(initialCfg) ||
		proof.SourceID != l.SourceID || proof.Dataset != l.Dataset || proof.Generation == "" || len(proof.Generation) > 128 || strings.ContainsAny(proof.Generation, "\r\n") ||
		proof.NotBefore.IsZero() || proof.ExpiresAt.Before(at) || at.Before(proof.NotBefore) || proof.ExpiresAt.Sub(proof.NotBefore) > 7*24*time.Hour || len(proof.Heads) == 0 || len(proof.Heads) > 32 {
		return nil, errEstablishedPrice
	}
	for sku, h := range proof.Heads {
		if !establishedHeadQualified(sku, h, proof) || h.Work != nil || h.Pending != nil || !h.LastObserved.IsZero() || h.Successor != nil || h.LastFastRequest != "" || h.RebasedRequestID != "" || h.SuccessorReceipt != nil {
			return nil, errEstablishedPrice
		}
	}
	state := establishedPriceState{Schema: establishedPriceSchema, Heads: proof.Heads}
	db := outboxPath + ".established-price-v1.json"
	if raw, e = establishedReadFile(db, 1<<20); e == nil {
		if establishedJSON(raw, &state) != nil || state.Schema != establishedPriceSchema || len(state.Heads) != len(proof.Heads) {
			return nil, errEstablishedPrice
		}
		for sku, h := range state.Heads {
			baseline, ok := proof.Heads[sku]
			if !ok || !establishedHeadQualified(sku, h, proof) || h.Owner.WooID != baseline.Owner.WooID || h.Owner.Sequence < baseline.Owner.Sequence {
				return nil, errEstablishedPrice
			}
			if h.Successor != nil && !qualifiedEstablishedSuccessor(h.Successor.Body, h) {
				return nil, errEstablishedPrice
			}
			if h.Work != nil && (!h.Work.Attempted || !validEstablishedPriceRequest(h.Work.Body, h.Owner)) {
				return nil, errEstablishedPrice
			}
		}
	} else if _, statErr := os.Lstat(db); !os.IsNotExist(statErr) {
		return nil, errEstablishedPrice
	}
	persist := func(next establishedPriceState) error {
		return persistSourceDeliveryState(db, ".source-established-price-*.tmp", next, 1<<20, errEstablishedPrice)
	}
	sourceKey := loadEstablishedSuccessorKey()
	if len(sourceKey) != ed25519.PrivateKeySize || bytes.Equal(sourceKey.Public().(ed25519.PublicKey), key) {
		return nil, errEstablishedPrice
	}
	t := &establishedPriceHTTP{base: origin, key: key, scope: proof, cfg: cfg, client: sourceDeliveryReceiptHTTPClient(), now: now, sourceKey: sourceKey}
	return &establishedPriceLane{state: state, persist: persist, transport: t}, nil
}
func validEstablishedPriceRequest(body establishedPriceRequest, owner establishedPriceOwner) bool {
	return body.Schema == establishedPriceSchema && body.Code == owner.Code && body.SourceID == owner.SourceID && body.Dataset == owner.Dataset && body.Generation == owner.Generation &&
		body.SourceSequence == owner.Sequence+1 && body.ExpectedRecordHash == owner.RecordHash && body.CanonicalInputHash == bareEstablishedPriceDigest(body.Patch) &&
		body.RequestID == establishedPriceRequestID(body)
}
func (t *establishedPriceHTTP) Offer(ctx context.Context, r establishedPriceRequest) (establishedPriceReceipt, error) {
	return t.do(ctx, r, false)
}
func (t *establishedPriceHTTP) Status(ctx context.Context, r establishedPriceRequest) (establishedPriceReceipt, error) {
	return t.do(ctx, r, true)
}
func (t *establishedPriceHTTP) do(ctx context.Context, r establishedPriceRequest, status bool) (establishedPriceReceipt, error) {
	cfg := t.cfg()
	origin, e := establishedPriceOrigin(cfg)
	seed, ok := t.scope.Heads[r.Code]
	if e != nil || !ok || origin != t.base || t.now().Before(t.scope.NotBefore) || !t.now().Before(t.scope.ExpiresAt) || sourceDeliveryDestinationKey(cfg) != t.scope.Destination ||
		r.Schema != establishedPriceSchema || r.SourceID != t.scope.SourceID || r.Dataset != t.scope.Dataset || r.Generation != t.scope.Generation ||
		r.SourceSequence <= seed.Owner.Sequence || r.CanonicalInputHash != bareEstablishedPriceDigest(r.Patch) || r.RequestID != establishedPriceRequestID(r) {
		return establishedPriceReceipt{}, errEstablishedPrice
	}
	secret, bearer, ok := protectedCreationLinkCredentials(cfg)
	if !ok {
		return establishedPriceReceipt{}, errEstablishedPrice
	}
	target := t.base + establishedEndpointPath
	if status {
		target += "/status"
	}
	raw, e := json.Marshal(r)
	if e != nil {
		return establishedPriceReceipt{}, errEstablishedPrice
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if e != nil {
		return establishedPriceReceipt{}, errEstablishedPrice
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set(updateout.ProductSyncSecretHeader, secret)
	res, e := t.client.Do(req)
	if e != nil {
		return establishedPriceReceipt{}, errEstablishedPrice
	}
	defer res.Body.Close()
	media, _, e := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if e != nil || media != "application/json" || res.StatusCode != http.StatusOK {
		return establishedPriceReceipt{}, errEstablishedPrice
	}
	raw, e = io.ReadAll(io.LimitReader(res.Body, establishedEnrollmentLimit+1))
	if e != nil {
		return establishedPriceReceipt{}, errEstablishedPrice
	}
	var v establishedPriceWireReceipt
	if establishedSignedOpen(raw, t.key, establishedReceiptPurpose, &v) != nil || v.Purpose != establishedReceiptPurpose || v.Origin != origin || v.Generation != t.scope.Generation ||
		v.RequestID != r.RequestID || v.WooID != seed.Owner.WooID || v.Code != r.Code || v.Sequence != r.SourceSequence {
		return establishedPriceReceipt{}, errEstablishedPrice
	}
	switch v.State {
	case "pending", "unknown":
		return establishedPriceReceipt{Outcome: v.State, RequestSHA256: v.RequestID}, nil
	case "committed":
		if !bareEstablishedPriceHash.MatchString(v.EffectHash) || !bareEstablishedPriceHash.MatchString(v.InputHash) {
			return establishedPriceReceipt{}, errEstablishedPrice
		}
		owner := seed.Owner
		owner.RecordHash = v.InputHash
		owner.Sequence = v.Sequence
		return establishedPriceReceipt{v.State, true, v.RequestID, v.EffectHash, owner}, nil
	default:
		return establishedPriceReceipt{}, errEstablishedPrice
	}
}
