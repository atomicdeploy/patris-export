package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

const immediatePath = "/wp-json/digitalogic/patris/immediate-update"

// immediateSelector is retained with the immutable bytes before the first
// offer. After any uncertain offer only receipt() may be called.
type immediateSelector struct {
	EventID      string           `json:"event_id"`
	Source       canonical.Source `json:"source"`
	GeneratedAt  string           `json:"generated_at"`
	BaseRevision string           `json:"base_revision"`
	BodySHA      string           `json:"body_sha256"`
}

type immediateReceipt struct {
	Schema string `json:"schema"`
	immediateSelector
	Effect string `json:"effect"`
	Status string `json:"status"`
}

type immediateTransport struct {
	origin       string
	sourceSecret string
	client       *http.Client
}

func newImmediateTransport(destination, sourceSecret string) (*immediateTransport, error) {
	u, e := url.Parse(destination)
	if e != nil || !protectedCreationLinkHTTPS(u) ||
		u.Path != "/wp-json/digitalogic/patris/product-sync" || strings.TrimSpace(sourceSecret) != sourceSecret ||
		sourceSecret == "" || strings.ContainsAny(sourceSecret, "\r\n") {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return &immediateTransport{
		origin: u.Scheme + "://" + u.Host, sourceSecret: sourceSecret,
		client: &http.Client{Transport: t, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}, nil
}

func (t *immediateTransport) exchange(ctx context.Context, raw []byte, expected immediateSelector, statusOnly bool) (*immediateReceipt, error) {
	if len(raw) == 0 || len(raw) > 2<<20 || expected.BodySHA != fmt.Sprintf("sha256:%x", sha256.Sum256(raw)) ||
		!validDiscoveryDigest(expected.EventID) || !validDiscoveryDigest(expected.BaseRevision) || !validDiscoveryDigest(expected.Source.Revision) {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	var input struct {
		EventID      string           `json:"event_id"`
		Source       canonical.Source `json:"source"`
		GeneratedAt  string           `json:"generated_at"`
		BaseRevision string           `json:"base_revision"`
		Type         string           `json:"event_type"`
	}
	if json.Unmarshal(raw, &input) != nil || input.EventID != expected.EventID || !input.Source.SameIdentity(expected.Source) ||
		input.GeneratedAt != expected.GeneratedAt || input.BaseRevision != expected.BaseRevision || input.Type != "update" {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	route := t.origin + immediatePath
	if statusOnly {
		route += "/receipt"
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, route, bytes.NewReader(raw))
	if e != nil {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set(updateout.ProductSyncSecretHeader, t.sourceSecret)
	res, e := t.client.Do(req)
	if e != nil {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	defer res.Body.Close()
	media, _, e := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if e != nil || media != "application/json" || res.StatusCode != http.StatusOK {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	var got struct {
		Success bool             `json:"success"`
		Data    immediateReceipt `json:"data"`
	}
	decoder := json.NewDecoder(io.LimitReader(res.Body, 65537))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&got) != nil || decoder.Decode(new(any)) != io.EOF || !got.Success ||
		got.Data.Schema != "digitalogic.patris-immediate-receipt.v1" || got.Data.Status != "applied" ||
		got.Data.EventID != expected.EventID || !got.Data.Source.SameIdentity(expected.Source) ||
		got.Data.GeneratedAt != expected.GeneratedAt || got.Data.BaseRevision != expected.BaseRevision ||
		got.Data.BodySHA != expected.BodySHA || !validDiscoveryDigest(got.Data.Effect) {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	return &got.Data, nil
}

// checkCapability performs only a scoped no-effect control-plane inquiry.
func (t *immediateTransport) checkCapability(ctx context.Context, source canonical.Source) error {
	body, e := json.Marshal(map[string]any{"source": map[string]string{"id": source.ID, "dataset": source.Dataset}})
	if e != nil || source.ID == "" || source.Dataset == "" {
		return errSingleWooDeltaPeerUnavailable
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, t.origin+immediatePath+"/capability", bytes.NewReader(body))
	if e != nil {
		return errSingleWooDeltaPeerUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(updateout.ProductSyncSecretHeader, t.sourceSecret)
	res, e := t.client.Do(req)
	if e != nil {
		return errSingleWooDeltaPeerUnavailable
	}
	defer res.Body.Close()
	media, _, e := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if e != nil || res.StatusCode != http.StatusOK || media != "application/json" {
		return errSingleWooDeltaPeerUnavailable
	}
	var got struct {
		Schema string `json:"schema"`
		Mode   string `json:"mode"`
		Kind   string `json:"kind"`
		Max    int    `json:"max_products"`
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 4097))
	dec.DisallowUnknownFields()
	if dec.Decode(&got) != nil || dec.Decode(new(any)) != io.EOF || got.Schema != "digitalogic.patris-immediate-capability.v1" ||
		got.Mode != "sender_immediate" || got.Kind != "update" || got.Max != creationLinkItemMax {
		return errSingleWooDeltaPeerUnavailable
	}
	return nil
}

// pinnedImmediateTransport performs the already-enrolled source capability
// inquiry. This function never submits an operation. Credentials stay in the
// existing machine environment and are never part of config or status.
func pinnedImmediateTransport(ctx context.Context, cfg appconfig.Config, parent *canonical.Envelope) (*immediateTransport, error) {
	d := updateout.Normalize(cfg.SendUpdates)
	p := d.SingleWooPeer
	if !d.SingleWooDelta || p == nil || parent == nil || canonical.ValidateEnvelopeIdentity(parent) != nil ||
		parent.InputMode != canonical.InputModePatrisInputs || !sourceDeliveryOutboxConfigured(d) ||
		!d.RequireContract || d.AllowRaw || d.Mode != "changes" || !creationLinkEnabled(d) ||
		p.SourceID != parent.Source.ID || p.SourceID != d.CreationLink.SourceID || p.SourceID != cfg.Canonical.SourceID ||
		p.Dataset != parent.Source.Dataset || p.Dataset != d.CreationLink.Dataset || p.ReceiverURL != d.URL {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	// Verify the canonical pricing authority is the same HTTPS origin. A
	// successful source capability alone cannot authorize an alternate owner.
	first, e := url.Parse(d.URL)
	authoritative, ve := url.Parse(pricingcatalog.Normalize(cfg.Canonical.Pricing).Digitalogic.BaseURL)
	if e != nil || ve != nil || !protectedCreationLinkHTTPS(first) || !protectedCreationLinkHTTPS(authoritative) ||
		commandOrigin(first) != commandOrigin(authoritative) {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	secret, e := updateout.ResolveProductSyncSecret(d)
	if e != nil {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	peer, e := newImmediateTransport(d.URL, secret)
	if e != nil {
		return nil, e
	}
	if e = peer.checkCapability(ctx, parent.Source); e != nil {
		return nil, e
	}
	return peer, nil
}

func enrolledImmediatePeer(ctx context.Context, cfg appconfig.Config, parent *canonical.Envelope) (immediateDelivery, error) {
	p := cfg.SendUpdates.SingleWooPeer
	if p == nil || !p.Apply {
		return nil, errSingleWooDeltaPeerUnavailable
	}
	return pinnedImmediateTransport(ctx, cfg, parent)
}
