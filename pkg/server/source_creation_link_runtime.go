package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/atomicdeploy/patris-export/pkg/appconfig"
	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/pricingcatalog"
	"github.com/atomicdeploy/patris-export/pkg/pricingtransport"
	"github.com/atomicdeploy/patris-export/pkg/updateout"
)

type protectedCreationLinkRuntime struct {
	server      *Server
	scope       string
	identity    canonical.Source
	namespace   string
	baseline    updateout.CreationLinkBaseline
	destination string
	deliveryURL string
	receiptURL  string
	commandWS   bool
	client      *http.Client // tests replace this only with a pinned local TLS client
}

func creationLinkEnabled(delivery updateout.Config) bool {
	return delivery.CreationLink != nil && delivery.CreationLink.Enabled
}

func newProtectedCreationLinkRuntime(s *Server, cfg appconfig.Config) (*protectedCreationLinkRuntime, error) {
	delivery := updateout.Normalize(cfg.SendUpdates)
	enrollment := delivery.CreationLink
	identity := canonical.SourceIdentity(s.currentDBPath(), cfg.Canonical.SourceID, "")
	if !creationLinkEnabled(delivery) || !delivery.CaptureProductCreations || !delivery.RequireContract || delivery.AllowRaw ||
		!cfg.Canonical.Enabled || !cfg.Server.Watch || cfg.Database.Raw || cfg.Convert.Raw || strings.TrimSpace(cfg.Canonical.SourceID) == "" ||
		!validLifecycleText(enrollment.ReceiverNamespace) || !validLifecycleText(enrollment.SourceID) || !validLifecycleText(enrollment.Dataset) ||
		identity.ID != enrollment.SourceID || identity.Dataset != enrollment.Dataset || sourceDeliveryDestinationKey(cfg) == "" {
		return nil, errSourceProductLifecycleScope
	}
	if _, err := time.Parse(time.RFC3339Nano, enrollment.Baseline.GeneratedAt); err != nil ||
		!validDiscoveryDigest(enrollment.Baseline.EventID) || !validDiscoveryDigest(enrollment.Baseline.Revision) {
		return nil, errSourceProductLifecycleScope
	}
	pricing := pricingcatalog.Normalize(cfg.Canonical.Pricing)
	base, baseErr := url.Parse(pricing.Digitalogic.BaseURL)
	send, sendErr := url.Parse(delivery.URL)
	if pricing.Mode != pricingcatalog.ModeDigitalogic || baseErr != nil || sendErr != nil || !protectedCreationLinkHTTPS(base) || !protectedCreationLinkHTTPS(send) ||
		commandOrigin(base) != commandOrigin(send) || !strings.HasSuffix(strings.TrimRight(send.Path, "/"), "/patris/product-sync") ||
		!portableEnvironmentReference(pricing.Digitalogic.BearerTokenEnv) || pricing.Digitalogic.BearerTokenEnv == delivery.ProductSyncSecretEnv {
		return nil, errSourceProductLifecycleScope
	}
	if _, _, ok := protectedCreationLinkCredentials(cfg); !ok {
		return nil, errSourceProductLifecycleScope
	}
	ws := pricing.Digitalogic.CommandWebSocketURL != ""
	if ws {
		if _, err := commandEndpoints(cfg); err != nil {
			return nil, errSourceProductLifecycleScope
		}
	}
	receiptURL, err := sourceDeliveryReceiptProbeURL(delivery.URL)
	if err != nil {
		return nil, errSourceProductLifecycleScope
	}
	destination := sourceDeliveryDestinationKey(cfg)
	return &protectedCreationLinkRuntime{
		server: s, scope: "sha256:" + destination, identity: identity,
		destination: destination, namespace: enrollment.ReceiverNamespace, baseline: enrollment.Baseline, deliveryURL: delivery.URL, receiptURL: receiptURL,
		commandWS: ws, client: sourceDeliveryReceiptHTTPClient(),
	}, nil
}

func protectedCreationLinkHTTPS(endpoint *url.URL) bool {
	return endpoint != nil && endpoint.Scheme == "https" && endpoint.Host != "" && endpoint.User == nil &&
		endpoint.RawPath == "" && endpoint.RawQuery == "" && !endpoint.ForceQuery && endpoint.Fragment == ""
}

func (rt *protectedCreationLinkRuntime) matchesBaseline(snapshot *canonical.Envelope) bool {
	if snapshot == nil || snapshot.EventType != "snapshot" || snapshot.Source.ID != rt.identity.ID ||
		snapshot.Source.Dataset != rt.identity.Dataset || snapshot.Source.Revision != rt.baseline.Revision {
		return false
	}
	// The watcher re-projects the same rows at a new generation time. Verify
	// that the original time and identity, not merely a matching revision
	// string, describe the full enrolled snapshot. This copy is never sent.
	original := *snapshot
	original.GeneratedAt, original.EventID = rt.baseline.GeneratedAt, rt.baseline.EventID
	return canonical.ValidateEnvelopeIdentity(&original) == nil
}

func protectedCreationLinkCredentials(cfg appconfig.Config) (sourceSecret, ownerToken string, ok bool) {
	secret, err := updateout.ResolveProductSyncSecret(updateout.Normalize(cfg.SendUpdates))
	token := strings.TrimSpace(os.Getenv(pricingcatalog.Normalize(cfg.Canonical.Pricing).Digitalogic.BearerTokenEnv))
	if err != nil || secret == "" || token == "" || secret == token || strings.ContainsAny(secret+token, "\r\n") {
		return "", "", false
	}
	return secret, token, true
}

func (rt *protectedCreationLinkRuntime) checkBody(cfg appconfig.Config, raw []byte) bool {
	if rt == nil || !creationLinkEnabled(cfg.SendUpdates) || sourceDeliveryDestinationKey(cfg) != rt.destination || len(raw) == 0 {
		return false
	}
	var envelope struct {
		Source canonical.Source `json:"source"`
	}
	return json.Unmarshal(raw, &envelope) == nil && envelope.Source.ID == rt.identity.ID && envelope.Source.Dataset == rt.identity.Dataset &&
		validDiscoveryDigest(envelope.Source.Revision)
}

// Every write goes through the pinned route chosen at startup. The WSS path
// uses the existing command and its exact data.json bytes; there is no HTTP
// fallback after a socket error. A caller has already persisted the attempt.
type protectedCreationPreparedWrite struct {
	rt     *protectedCreationLinkRuntime
	client pricingCommandConnection
}

func (rt *protectedCreationLinkRuntime) prepareWrite(ctx context.Context, cfg appconfig.Config, raw []byte) (*protectedCreationPreparedWrite, error) {
	if !rt.checkBody(cfg, raw) {
		return nil, errSourceProductLifecycleScope
	}
	if _, _, ok := protectedCreationLinkCredentials(cfg); !ok {
		return nil, &pricingtransport.Error{Code: "invalid_configuration"}
	}
	p := &protectedCreationPreparedWrite{rt: rt}
	if rt.commandWS {
		client, err := rt.server.pricingCommandClientPolicy(cfg, false)
		if err != nil {
			return nil, err
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		if err := client.PrepareReceive(ctx); err != nil {
			_ = client.Close()
			return nil, err
		}
		p.client = client
	}
	return p, nil
}

func (p *protectedCreationPreparedWrite) close() {
	if p != nil && p.client != nil {
		_ = p.client.Close()
	}
}

func (rt *protectedCreationLinkRuntime) write(ctx context.Context, cfg appconfig.Config, raw []byte, replyLimit int) ([]byte, int, error) {
	p, err := rt.prepareWrite(ctx, cfg, raw)
	if err != nil {
		return nil, 0, err
	}
	defer p.close()
	return p.write(ctx, cfg, raw, replyLimit)
}

func (p *protectedCreationPreparedWrite) write(ctx context.Context, cfg appconfig.Config, raw []byte, replyLimit int) ([]byte, int, error) {
	if p.client != nil {
		ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		data, err := p.client.Receive(ctx, raw)
		if err != nil {
			// The actual command client only exposes its closed remote code,
			// never its message, URL or unbounded response. Preserve it for
			// the durable delivery diagnostic without authorizing any retry.
			var classified interface{ SafeTransportFailure() (string, bool) }
			if errors.As(err, &classified) {
				value, unknown := classified.SafeTransportFailure()
				return nil, 0, &pricingtransport.Error{Code: closedWitnessFailureCode(value, "transport_unavailable"), OutcomeUnknown: unknown}
			}
			return nil, 0, errSourceDeliveryReceiptProbe
		}
		if !json.Valid(data) || len(data) > replyLimit {
			return nil, 0, errSourceDeliveryReceiptProbe
		}
		response, err := json.Marshal(struct {
			Success bool            `json:"success"`
			Data    json.RawMessage `json:"data"`
		}{true, data})
		if err != nil || len(response) > replyLimit {
			return nil, 0, errSourceDeliveryReceiptProbe
		}
		return response, http.StatusOK, nil
	}
	return p.rt.post(ctx, cfg, p.rt.deliveryURL, raw, replyLimit)
}

// Read-only status stays on the established HTTPS receipt route for either
// write transport. This method has no ability to re-issue a catalog write.
func (rt *protectedCreationLinkRuntime) status(ctx context.Context, cfg appconfig.Config, raw []byte, limit int) ([]byte, int, error) {
	if !rt.checkBody(cfg, raw) {
		return nil, 0, errSourceProductLifecycleScope
	}
	return rt.post(ctx, cfg, rt.receiptURL, raw, limit)
}

func (rt *protectedCreationLinkRuntime) post(ctx context.Context, cfg appconfig.Config, target string, raw []byte, limit int) ([]byte, int, error) {
	secret, token, ok := protectedCreationLinkCredentials(cfg)
	if !ok || (target != rt.deliveryURL && target != rt.receiptURL) {
		return nil, 0, errSourceDeliveryReceiptProbe
	}
	requested, _ := time.ParseDuration(updateout.Normalize(cfg.SendUpdates).Timeout)
	if requested <= 0 {
		requested = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, min(requested, 30*time.Second))
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(raw))
	if err != nil {
		return nil, 0, errSourceDeliveryReceiptProbe
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set(updateout.ProductSyncSecretHeader, secret)
	response, err := rt.client.Do(request)
	if err != nil {
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		return nil, 0, errSourceDeliveryReceiptProbe
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, response.StatusCode, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, int64(limit)+1))
	if err != nil || len(body) > limit {
		return nil, 0, errSourceDeliveryReceiptProbe
	}
	return body, response.StatusCode, nil
}
