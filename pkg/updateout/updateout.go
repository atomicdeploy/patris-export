package updateout

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/atomicdeploy/patris-export/pkg/canonical"
	"github.com/atomicdeploy/patris-export/pkg/recorddiff"
	"github.com/atomicdeploy/patris-export/pkg/recordsink"
)

type Config struct {
	CoordinatorIngress      *CoordinatorIngressConfig `json:"coordinator_ingress,omitempty" yaml:"coordinator_ingress,omitempty" toml:"coordinator_ingress,omitempty"`
	Enabled                 bool                      `json:"enabled" yaml:"enabled" toml:"enabled"`
	URL                     string                    `json:"url,omitempty" yaml:"url,omitempty" toml:"url,omitempty"`
	Method                  string                    `json:"method,omitempty" yaml:"method,omitempty" toml:"method,omitempty"`
	Format                  string                    `json:"format,omitempty" yaml:"format,omitempty" toml:"format,omitempty"`
	Mode                    string                    `json:"mode,omitempty" yaml:"mode,omitempty" toml:"mode,omitempty"`
	Initial                 bool                      `json:"initial" yaml:"initial" toml:"initial"`
	AllowRaw                bool                      `json:"allow_raw,omitempty" yaml:"allow_raw,omitempty" toml:"allow_raw,omitempty"`
	RequireContract         bool                      `json:"require_contract,omitempty" yaml:"require_contract,omitempty" toml:"require_contract,omitempty"`
	CaptureProductCreations bool                      `json:"capture_product_creations,omitempty" yaml:"capture_product_creations,omitempty" toml:"capture_product_creations,omitempty"`
	CreationLink            *CreationLinkConfig       `json:"creation_link,omitempty" yaml:"creation_link,omitempty" toml:"creation_link,omitempty"`
	LifecycleStream         *LifecycleStreamConfig    `json:"lifecycle_stream,omitempty" yaml:"lifecycle_stream,omitempty" toml:"lifecycle_stream,omitempty"`
	Timeout                 string                    `json:"timeout,omitempty" yaml:"timeout,omitempty" toml:"timeout,omitempty"`
	RetryAttempts           int                       `json:"retry_attempts,omitempty" yaml:"retry_attempts,omitempty" toml:"retry_attempts,omitempty"`
	RetryBackoff            string                    `json:"retry_backoff,omitempty" yaml:"retry_backoff,omitempty" toml:"retry_backoff,omitempty"`
	ProductSyncSecretEnv    string                    `json:"product_sync_secret_env,omitempty" yaml:"product_sync_secret_env,omitempty" toml:"product_sync_secret_env,omitempty"`
	Headers                 map[string]string         `json:"headers,omitempty" yaml:"headers,omitempty" toml:"headers,omitempty"`
	Command                 []string                  `json:"command,omitempty" yaml:"command,omitempty" toml:"command,omitempty"`
}

// CoordinatorIngressConfig enables the outward source-only handoff. No
// destination status, retries, product owner IDs, or credential values live here.
type CoordinatorIngressConfig struct {
	Enabled                  bool   `json:"enabled" yaml:"enabled" toml:"enabled"`
	URL                      string `json:"url" yaml:"url" toml:"url"`
	SourceID                 string `json:"source_id" yaml:"source_id" toml:"source_id"`
	Dataset                  string `json:"dataset" yaml:"dataset" toml:"dataset"`
	InitialRevision          string `json:"initial_revision" yaml:"initial_revision" toml:"initial_revision"`
	TLSSPKISHA256            string `json:"tls_spki_sha256" yaml:"tls_spki_sha256" toml:"tls_spki_sha256"`
	TLSClientIdentityFileEnv string `json:"tls_client_identity_file_env" yaml:"tls_client_identity_file_env" toml:"tls_client_identity_file_env"`
	TokenEnv                 string `json:"token_env" yaml:"token_env" toml:"token_env"`
	ReadTokenEnv             string `json:"read_token_env" yaml:"read_token_env" toml:"read_token_env"`
	AckPublicKey             string `json:"ack_public_key" yaml:"ack_public_key" toml:"ack_public_key"`
	StockFactSignerFileEnv   string `json:"stock_fact_signer_file_env,omitempty" yaml:"stock_fact_signer_file_env,omitempty" toml:"stock_fact_signer_file_env,omitempty"`
	StockFactPublicKey       string `json:"stock_fact_public_key,omitempty" yaml:"stock_fact_public_key,omitempty" toml:"stock_fact_public_key,omitempty"`
}

// CreationLinkConfig is an explicit enrollment of one existing protected
// product-sync receiver, not an additional destination or credential.
type CreationLinkConfig struct {
	Enabled           bool                 `json:"enabled" yaml:"enabled" toml:"enabled"`
	SourceID          string               `json:"source_id" yaml:"source_id" toml:"source_id"`
	Dataset           string               `json:"dataset" yaml:"dataset" toml:"dataset"`
	ReceiverNamespace string               `json:"receiver_namespace" yaml:"receiver_namespace" toml:"receiver_namespace"`
	Baseline          CreationLinkBaseline `json:"baseline" yaml:"baseline" toml:"baseline"`
}

// CreationLinkBaseline names the receiver's completely applied original
// catalog input when the creation journal is enrolled. It is not a new event.
type CreationLinkBaseline struct {
	EventID     string `json:"event_id" yaml:"event_id" toml:"event_id"`
	Revision    string `json:"revision" yaml:"revision" toml:"revision"`
	GeneratedAt string `json:"generated_at" yaml:"generated_at" toml:"generated_at"`
}

// LifecycleStreamConfig authorizes one machine subscriber to the existing
// V4 product-creation journal. TokenEnv is a dedicated server-local credential
// reference, not a catalog, broker, provider or owner-read credential.
type LifecycleStreamConfig struct {
	Enabled                   bool   `json:"enabled" yaml:"enabled" toml:"enabled"`
	ConsumerID                string `json:"consumer_id" yaml:"consumer_id" toml:"consumer_id"`
	TokenEnv                  string `json:"token_env" yaml:"token_env" toml:"token_env"`
	NotifyTelegram            bool   `json:"notify_telegram,omitempty" yaml:"notify_telegram,omitempty" toml:"notify_telegram,omitempty"`
	TrackUpdates              bool   `json:"track_updates,omitempty" yaml:"track_updates,omitempty" toml:"track_updates,omitempty"`
	TrackWooEvidence          bool   `json:"track_woo_evidence,omitempty" yaml:"track_woo_evidence,omitempty" toml:"track_woo_evidence,omitempty"`
	StageTrackedWoo           bool   `json:"stage_tracked_woo,omitempty" yaml:"stage_tracked_woo,omitempty" toml:"stage_tracked_woo,omitempty"`
	TrackStockReorder         bool   `json:"track_stock_reorder,omitempty" yaml:"track_stock_reorder,omitempty" toml:"track_stock_reorder,omitempty"`
	StreamNativeOrders        bool   `json:"stream_native_orders,omitempty" yaml:"stream_native_orders,omitempty" toml:"stream_native_orders,omitempty"`
	NativeInvoicePDFDirectory string `json:"native_invoice_pdf_directory,omitempty" yaml:"native_invoice_pdf_directory,omitempty" toml:"native_invoice_pdf_directory,omitempty"`
	NativeInvoicePDFScopeSHA  string `json:"native_invoice_pdf_scope_sha256,omitempty" yaml:"native_invoice_pdf_scope_sha256,omitempty" toml:"native_invoice_pdf_scope_sha256,omitempty"`
	StreamNativeInvoicePDFs   bool   `json:"stream_native_invoice_pdfs,omitempty" yaml:"stream_native_invoice_pdfs,omitempty" toml:"stream_native_invoice_pdfs,omitempty"`
	NativeOrderBookSHA        string `json:"native_order_book_sha256,omitempty" yaml:"native_order_book_sha256,omitempty" toml:"native_order_book_sha256,omitempty"`
	NativeOrderFiscalYear     string `json:"native_order_fiscal_year,omitempty" yaml:"native_order_fiscal_year,omitempty" toml:"native_order_fiscal_year,omitempty"`
}

// ProductSyncSecretHeader is the single reserved machine-credential header
// shared by canonical product delivery and tightly scoped companion clients.
// Secret values always come from ProductSyncSecretEnv and never from config
// header maps.
const ProductSyncSecretHeader = "X-Patris-Product-Sync-Secret"

const productSyncSecretHeader = ProductSyncSecretHeader

// Receiver-reported product counts use a stable, architecture-independent
// bound. A receiver may enforce a lower storage bound, but a
// response above this limit is never safe to accept as delivery state.
const maxReceiverReportedProducts uint64 = 1<<31 - 1

const maxReceiverDeferredDetails = 100

var (
	errReceiverRejected         = errors.New("receiver rejected request")
	errReceiverHTTPStatus       = errors.New("receiver returned non-success HTTP status")
	errReceiverIdentityMismatch = errors.New("receiver event identity mismatch")
	errReceiverStateMissing     = errors.New("receiver response is missing product-sync delivery state")
	errReceiverStateInvalid     = errors.New("receiver response has inconsistent product-sync delivery state")
	errInvalidDestination       = errors.New("invalid destination URL")
	errRequestFailed            = errors.New("request failed")
	errResponseReadFailed       = errors.New("response read failed")
)

// DeliveryResult exposes the receiver's durable-apply state without retaining
// its response body or any credential material. Generic webhooks leave Status
// and EventID empty.
type DeliveryResult struct {
	FailureCode       string
	OutcomeUnknown    *bool
	ReceiverTiming    *ReceiverTiming
	HTTPTrace         *HTTPAttemptTiming
	Delivery          *DeliveryReceipt
	HTTPStatus        int
	Status            string
	EventID           string
	Retryable         bool
	PendingProducts   int
	DeferredProducts  int
	DeferredMissing   int
	DeferredAmbiguous int
	Attempts          int
}

// DiagnosticSummary returns only sanitized receiver state. It deliberately
// has no access to response bodies, product identities, endpoint query
// strings, request headers, or credentials.
func (result DeliveryResult) DiagnosticSummary() string {
	return fmt.Sprintf(
		"status=%s event_id=%s attempts=%d pending_products=%d deferred_products=%d deferred_missing=%d deferred_ambiguous=%d",
		safeToken(result.Status), safeToken(result.EventID), result.Attempts,
		result.PendingProducts, result.DeferredProducts,
		result.DeferredMissing, result.DeferredAmbiguous,
	)
}

// DeliveryError is safe to print. Endpoint query strings, response bodies,
// request headers, and transport error strings are deliberately excluded.
type DeliveryError struct {
	FailureCode      string
	OutcomeUnknown   *bool
	Endpoint         string
	HTTPStatus       int
	Status           string
	Attempts         int
	PendingProducts  int
	DeferredProducts int
	Retryable        bool
	Reason           string
}

func (e *DeliveryError) Error() string {
	parts := []string{"send update"}
	if e.Endpoint != "" {
		parts = append(parts, "to "+e.Endpoint)
	}
	if e.HTTPStatus != 0 {
		parts = append(parts, fmt.Sprintf("returned HTTP %d", e.HTTPStatus))
	}
	if e.Status != "" {
		parts = append(parts, "status="+e.Status)
	}
	if e.PendingProducts > 0 {
		parts = append(parts, fmt.Sprintf("pending_products=%d", e.PendingProducts))
	}
	if e.DeferredProducts > 0 {
		parts = append(parts, fmt.Sprintf("deferred_products=%d", e.DeferredProducts))
	}
	if e.Attempts > 0 {
		parts = append(parts, fmt.Sprintf("attempts=%d", e.Attempts))
	}
	if e.Retryable {
		parts = append(parts, "retryable=true")
	}
	if e.Reason != "" {
		parts = append(parts, e.Reason)
	}
	return strings.Join(parts, " ")
}

type Event struct {
	Type      string `json:"type"`
	Timestamp string `json:"timestamp"`
	// SourceObservedAt is process-local delivery metadata. It is deliberately
	// excluded from webhook/command payloads so Timestamp retains its existing
	// materialization-time contract for generic consumers.
	SourceObservedAt time.Time                `json:"-"`
	Source           string                   `json:"source,omitempty"`
	Raw              bool                     `json:"raw,omitempty"`
	Records          []map[string]interface{} `json:"records,omitempty"`
	Changes          *recorddiff.ChangeSet    `json:"changes,omitempty"`
	KeyField         string                   `json:"key_field,omitempty"`
	Contract         *canonical.Envelope      `json:"contract,omitempty"`
	SnapshotContract *canonical.Envelope      `json:"snapshot_contract,omitempty"`
}

func Normalize(cfg Config) Config {
	cfg.URL = strings.TrimSpace(cfg.URL)
	cfg.Method = strings.ToUpper(strings.TrimSpace(cfg.Method))
	if cfg.Method == "" {
		cfg.Method = http.MethodPost
	}
	cfg.Format = strings.ToLower(strings.TrimSpace(cfg.Format))
	if cfg.Format == "" {
		cfg.Format = "json"
	}
	if cfg.Format != "csv" {
		cfg.Format = "json"
	}
	cfg.Mode = strings.ToLower(strings.TrimSpace(cfg.Mode))
	switch cfg.Mode {
	case "", "changes", "change", "diff":
		cfg.Mode = "changes"
	case "full", "snapshot", "records":
		cfg.Mode = "full"
	default:
		cfg.Mode = "changes"
	}
	if cfg.Timeout == "" {
		cfg.Timeout = "10s"
	}
	if cfg.RetryAttempts <= 0 {
		cfg.RetryAttempts = 1
	}
	if cfg.RetryAttempts > 10 {
		cfg.RetryAttempts = 10
	}
	if cfg.RetryBackoff == "" {
		cfg.RetryBackoff = "1s"
	}
	cfg.ProductSyncSecretEnv = strings.TrimSpace(cfg.ProductSyncSecretEnv)
	return cfg
}

func Dispatch(ctx context.Context, cfg Config, event Event) error {
	_, err := DispatchWithResult(ctx, cfg, event)
	return err
}

// DispatchWithResult sends through the shared HTTP/command update path and
// returns product-sync receiver state when the destination supplies it.
func DispatchWithResult(ctx context.Context, cfg Config, event Event) (DeliveryResult, error) {
	if cfg.CoordinatorIngress != nil && cfg.CoordinatorIngress.Enabled {
		return DeliveryResult{}, errors.New("direct catalog dispatch is disabled for coordinator handoff mode")
	}
	cfg = Normalize(cfg)
	if !cfg.Enabled {
		return DeliveryResult{}, nil
	}
	if event.Raw && !cfg.AllowRaw {
		return DeliveryResult{}, fmt.Errorf("raw outbound updates are disabled; enable allow_raw explicitly only for a trusted non-integration destination")
	}
	if cfg.RequireContract {
		if cfg.Format != "json" {
			return DeliveryResult{}, fmt.Errorf("require_contract requires JSON delivery")
		}
		if selectedContract(cfg, event) == nil {
			return DeliveryResult{}, fmt.Errorf("outbound destination requires a canonical contract")
		}
	}
	if err := validateSecretConfig(cfg, event); err != nil {
		return DeliveryResult{}, err
	}
	if event.Timestamp == "" {
		event.Timestamp = time.Now().Format(time.RFC3339)
	}
	var errs []error
	var result DeliveryResult
	if cfg.URL != "" {
		var err error
		result, err = sendHTTP(ctx, cfg, event)
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(cfg.Command) > 0 {
		if err := runCommand(ctx, cfg, event); err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return result, errors.Join(errs...)
	}
	return result, nil
}

func sendHTTP(ctx context.Context, cfg Config, event Event) (DeliveryResult, error) {
	body, contentType, err := encode(cfg, event)
	if err != nil {
		return DeliveryResult{}, err
	}
	timeout, _ := time.ParseDuration(cfg.Timeout)
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	backoff, backoffErr := time.ParseDuration(cfg.RetryBackoff)
	if backoffErr != nil {
		backoff = time.Second
	}
	if backoff < 0 {
		backoff = 0
	}
	if backoff > 30*time.Second {
		backoff = 30 * time.Second
	}
	secret, err := resolveProductSyncSecret(cfg)
	if err != nil {
		return DeliveryResult{}, err
	}
	contract := selectedContract(cfg, event)
	if exchange, ok := ctx.Value(productSyncExchangeKey{}).(ProductSyncExchange); ok && exchange != nil {
		if secret == "" || contract == nil {
			return DeliveryResult{}, errInvalidDestination
		}
		result := DeliveryResult{Attempts: 1}
		response, exchangeErr := exchange(ctx, body)
		if exchangeErr != nil {
			var safe interface{ SafeTransportFailure() (string, bool) }
			if errors.As(exchangeErr, &safe) {
				code, unknown := safe.SafeTransportFailure()
				result.FailureCode = safeExchangeFailureCode(code)
				result.OutcomeUnknown = &unknown
			}
			return result, deliveryError(safeEndpoint(cfg.URL), result, false, "persistent exchange failed")
		}
		result.HTTPStatus = http.StatusOK
		return classifyHTTPResponse(result, response, contract, true)
	}
	endpoint := safeEndpoint(cfg.URL)
	client := http.DefaultClient
	if secret != "" {
		client = pinnedProductSyncHTTPClient()
	}
	var result DeliveryResult
	for attempt := 1; attempt <= cfg.RetryAttempts; attempt++ {
		result = DeliveryResult{Attempts: attempt}
		result, err = sendHTTPAttempt(ctx, client, timeout, cfg, event, contract, body, contentType, secret, result)
		if err == nil && !result.Retryable {
			return result, nil
		}
		if result.Retryable && attempt < cfg.RetryAttempts {
			if err := waitForRetry(ctx, backoff); err != nil {
				return result, deliveryError(endpoint, result, true, "delivery cancelled")
			}
			continue
		}
		reason := deliveryReason(err, result)
		return result, deliveryError(endpoint, result, result.Retryable, reason)
	}
	return result, deliveryError(endpoint, result, result.Retryable, "delivery failed")
}

// pinnedProductSyncHTTPClient is the narrow release-time bypass for the one
// authenticated product-sync origin. Transforming ambient proxies previously
// changed or stranded large canonical deliveries. Credentials remain
// header-only and redirects remain forbidden. First-class explicit proxy
// configuration and diagnostics are tracked separately.
func pinnedProductSyncHTTPClient() *http.Client {
	return sharedProductSyncHTTPClient()
}

// Retain the transport pool across deliveries. Request deadlines remain scoped
// to each attempt; Go's transport pools connections by destination.
var sharedProductSyncHTTPClient = sync.OnceValue(func() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	return &http.Client{
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
})

func sendHTTPAttempt(
	ctx context.Context,
	client *http.Client,
	timeout time.Duration,
	cfg Config,
	event Event,
	contract *canonical.Envelope,
	body []byte,
	contentType string,
	secret string,
	result DeliveryResult,
) (DeliveryResult, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	trace := newHTTPAttemptTrace()
	reqCtx = trace.context(reqCtx)
	req, err := http.NewRequestWithContext(reqCtx, cfg.Method, cfg.URL, bytes.NewReader(body))
	if err != nil {
		return result, errInvalidDestination
	}
	applyHeaders(req, cfg, event, contract, contentType, secret)
	resp, err := client.Do(req)
	if err != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		result.Retryable = true
		result.HTTPTrace = trace.snapshot(nil)
		return result, errRequestFailed
	}
	bodyStarted := time.Now()
	responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	resp.Body.Close()
	result.HTTPTrace = trace.snapshot(&bodyStarted)
	result.HTTPStatus = resp.StatusCode
	if readErr != nil {
		result.Retryable = true
		return result, errResponseReadFailed
	}
	return classifyHTTPResponse(result, responseBody, contract, cfg.ProductSyncSecretEnv != "")
}

func applyHeaders(req *http.Request, cfg Config, event Event, contract *canonical.Envelope, contentType, secret string) {
	for key, value := range cfg.Headers {
		req.Header.Set(key, value)
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("User-Agent", "patris-export")
	req.Header.Set("X-Patris-Event", event.Type)
	source := event.Source
	if contract != nil && strings.TrimSpace(contract.Source.ID) != "" {
		source = contract.Source.ID
	}
	req.Header.Set("X-Patris-Source", source)
	if contract != nil {
		req.Header.Set("X-Patris-Contract", contract.Schema)
		req.Header.Set("X-Patris-Event-ID", contract.EventID)
	}
	if secret != "" {
		req.Header.Set(ProductSyncSecretHeader, secret)
	}
}

func validateSecretConfig(cfg Config, event Event) error {
	for key := range cfg.Headers {
		if isProductSyncSecretHeader(key) {
			return fmt.Errorf("product-sync secret headers are reserved; set product_sync_secret_env to an environment-variable name instead of storing the secret in headers")
		}
	}
	if cfg.ProductSyncSecretEnv == "" {
		return nil
	}
	if !validEnvName(cfg.ProductSyncSecretEnv) {
		return fmt.Errorf("product_sync_secret_env must be a portable environment-variable name")
	}
	contract := selectedContract(cfg, event)
	if cfg.URL == "" || cfg.Format != "json" || contract == nil || contract.Schema != canonical.ContractName {
		return fmt.Errorf("product_sync_secret_env requires an HTTP JSON patris.product-sync contract destination")
	}
	endpoint, err := url.Parse(cfg.URL)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" {
		return fmt.Errorf("product_sync_secret_env requires a valid HTTP or HTTPS destination")
	}
	if endpoint.User != nil || endpoint.RawQuery != "" {
		return fmt.Errorf("product-sync destination must not contain user info or query parameters; authentication is header-only")
	}
	if endpoint.Scheme != "https" && !isLoopbackHost(endpoint.Hostname()) {
		return fmt.Errorf("product-sync destination requires HTTPS except for loopback test or development hosts")
	}
	return nil
}

func isProductSyncSecretHeader(key string) bool {
	key = strings.ToLower(strings.TrimSpace(key))
	return key == "product-sync-secret" || strings.HasSuffix(key, "-product-sync-secret")
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(strings.TrimSpace(host), "localhost") {
		return true
	}
	address := net.ParseIP(strings.TrimSpace(host))
	return address != nil && address.IsLoopback()
}

func validEnvName(value string) bool {
	for index, r := range value {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_' || (index > 0 && r >= '0' && r <= '9') {
			continue
		}
		return false
	}
	return value != ""
}

func resolveProductSyncSecret(cfg Config) (string, error) {
	if cfg.ProductSyncSecretEnv == "" {
		return "", nil
	}
	secret, exists := os.LookupEnv(cfg.ProductSyncSecretEnv)
	secret = strings.TrimSpace(secret)
	if !exists || secret == "" {
		return "", fmt.Errorf("product-sync secret environment variable %q is missing or empty", cfg.ProductSyncSecretEnv)
	}
	return secret, nil
}

// ResolveProductSyncSecret reads the protected product-sync credential named
// by cfg without placing its value in persisted configuration. Callers must
// keep returned values out of logs, errors, response bodies, and workbooks.
func ResolveProductSyncSecret(cfg Config) (string, error) {
	cfg = Normalize(cfg)
	if !validEnvName(cfg.ProductSyncSecretEnv) {
		return "", fmt.Errorf("product_sync_secret_env must be a portable environment-variable name")
	}
	return resolveProductSyncSecret(cfg)
}

type receiverResponseData struct {
	ReceiverTiming         json.RawMessage  `json:"receiver_timing_ms"`
	Delivery               *DeliveryReceipt `json:"delivery"`
	Status                 json.RawMessage  `json:"status"`
	EventID                json.RawMessage  `json:"event_id"`
	Retryable              json.RawMessage  `json:"retryable"`
	PendingProducts        json.RawMessage  `json:"pending_products"`
	DeferredProducts       json.RawMessage  `json:"deferred_products"`
	DeferredReconciliation json.RawMessage  `json:"deferred_reconciliation"`
}

type receiverResponse struct {
	Success *bool                `json:"success"`
	Code    string               `json:"code"`
	Data    receiverResponseData `json:"data"`
	Details struct {
		Retryable bool `json:"retryable"`
	} `json:"details"`
}

func classifyHTTPResponse(result DeliveryResult, body []byte, contract *canonical.Envelope, requireReceiverResponse bool) (DeliveryResult, error) {
	var decoded receiverResponse
	isProductSync := contract != nil && contract.Schema == canonical.ContractName
	decodedOK := isProductSync && len(bytes.TrimSpace(body)) > 0 && json.Unmarshal(body, &decoded) == nil && decoded.Success != nil
	receiverRejected := false
	var receiverStateError error
	if decodedOK {
		if *decoded.Success {
			if err := applySuccessfulReceiverState(&result, decoded.Data); err != nil {
				receiverStateError = err
			} else if contract != nil && result.EventID != contract.EventID {
				result.Retryable = false
				return result, errReceiverIdentityMismatch
			} else if err := validateReceiverState(result); err != nil {
				result.Retryable = false
				return result, err
			}
		} else {
			receiverRejected = true
			status, _ := receiverString(decoded.Data.Status)
			retryable, _ := receiverBool(decoded.Data.Retryable)
			result.Status = safeToken(status)
			result.Retryable = retryable || decoded.Details.Retryable
			if result.Status == "" {
				result.Status = safeToken(decoded.Code)
			}
		}
	}
	if result.HTTPStatus < 200 || result.HTTPStatus >= 300 {
		if retryableHTTPStatus(result.HTTPStatus) {
			result.Retryable = true
		}
		return result, errReceiverHTTPStatus
	}
	if receiverStateError != nil {
		result.Retryable = false
		return result, receiverStateError
	}
	if receiverRejected {
		return result, errReceiverRejected
	}
	if requireReceiverResponse {
		if !decodedOK || result.Status == "" || result.EventID == "" || contract == nil || result.EventID != contract.EventID {
			result.Retryable = false
			return result, errReceiverStateMissing
		}
	}
	return result, nil
}

func applySuccessfulReceiverState(result *DeliveryResult, data receiverResponseData) error {
	var timing ReceiverTiming
	if len(data.ReceiverTiming) > 0 && string(data.ReceiverTiming) != "null" && json.Unmarshal(data.ReceiverTiming, &timing) == nil && timing.valid() {
		result.ReceiverTiming = &timing
	}
	status, err := requiredReceiverString(data.Status)
	if err != nil {
		return err
	}
	eventID, err := requiredReceiverString(data.EventID)
	if err != nil {
		return err
	}
	retryable, err := requiredReceiverBool(data.Retryable)
	if err != nil {
		return err
	}
	pendingProducts, err := requiredReceiverProductCount(data.PendingProducts)
	if err != nil {
		return err
	}
	deferredProducts, err := requiredReceiverProductCount(data.DeferredProducts)
	if err != nil {
		return err
	}
	deferredMissing, deferredAmbiguous, err := parseDeferredReconciliation(
		data.DeferredReconciliation,
		deferredProducts,
	)
	if err != nil {
		return err
	}

	result.Status = status
	result.Delivery = data.Delivery
	result.EventID = eventID
	result.Retryable = retryable
	result.PendingProducts = pendingProducts
	result.DeferredProducts = deferredProducts
	result.DeferredMissing = deferredMissing
	result.DeferredAmbiguous = deferredAmbiguous
	if result.Status == "" || result.EventID == "" {
		return errReceiverStateInvalid
	}
	return nil
}

func requiredReceiverString(raw json.RawMessage) (string, error) {
	value, err := receiverString(raw)
	if err != nil || value == "" {
		return "", errReceiverStateInvalid
	}
	return value, nil
}

func receiverString(raw json.RawMessage) (string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return "", errReceiverStateInvalid
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", errReceiverStateInvalid
	}
	return strings.TrimSpace(value), nil
}

func requiredReceiverBool(raw json.RawMessage) (bool, error) {
	return receiverBool(raw)
}

func receiverBool(raw json.RawMessage) (bool, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return false, errReceiverStateInvalid
	}
	var value bool
	if err := json.Unmarshal(raw, &value); err != nil {
		return false, errReceiverStateInvalid
	}
	return value, nil
}

func receiverProductCount(raw json.RawMessage) (int, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, errReceiverStateInvalid
	}
	var count uint64
	if err := json.Unmarshal(raw, &count); err != nil || count > maxReceiverReportedProducts {
		return 0, errReceiverStateInvalid
	}
	return int(count), nil
}

type receiverDeferredReconciliation struct {
	Missing          json.RawMessage   `json:"missing"`
	Ambiguous        json.RawMessage   `json:"ambiguous"`
	Details          []json.RawMessage `json:"details"`
	DetailsTruncated json.RawMessage   `json:"details_truncated"`
}

func parseDeferredReconciliation(raw json.RawMessage, total int) (int, int, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return 0, 0, nil
	}
	if bytes.Equal(raw, []byte("null")) {
		return 0, 0, errReceiverStateInvalid
	}
	var summary receiverDeferredReconciliation
	if err := json.Unmarshal(raw, &summary); err != nil {
		return 0, 0, errReceiverStateInvalid
	}
	missing, err := requiredReceiverProductCount(summary.Missing)
	if err != nil {
		return 0, 0, err
	}
	ambiguous, err := requiredReceiverProductCount(summary.Ambiguous)
	if err != nil {
		return 0, 0, err
	}
	truncated, err := requiredReceiverProductCount(summary.DetailsTruncated)
	if err != nil {
		return 0, 0, err
	}
	if summary.Details == nil || len(summary.Details) > maxReceiverDeferredDetails {
		return 0, 0, errReceiverStateInvalid
	}
	for _, detail := range summary.Details {
		detail = bytes.TrimSpace(detail)
		if len(detail) < 2 || detail[0] != '{' || detail[len(detail)-1] != '}' {
			return 0, 0, errReceiverStateInvalid
		}
	}
	deferred := uint64(total)
	if uint64(missing)+uint64(ambiguous) != deferred || uint64(len(summary.Details))+uint64(truncated) != deferred {
		return 0, 0, errReceiverStateInvalid
	}
	return missing, ambiguous, nil
}

func requiredReceiverProductCount(raw json.RawMessage) (int, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return 0, errReceiverStateInvalid
	}
	return receiverProductCount(raw)
}

func validateReceiverState(result DeliveryResult) error {
	switch result.Status {
	case "accepted", "already_current", "replayed", "recovered":
		if result.Retryable || result.PendingProducts != 0 {
			return errReceiverStateInvalid
		}
	case "unapplied":
		if result.Retryable || result.PendingProducts+result.DeferredProducts <= 0 || result.Delivery == nil ||
			result.Delivery.Status != "pending" || result.Delivery.PendingProducts != result.PendingProducts ||
			result.Delivery.DeferredProducts != result.DeferredProducts {
			return errReceiverStateInvalid
		}
	case "partially_applied", "retry_pending":
		if !result.Retryable || result.PendingProducts <= 0 {
			return errReceiverStateInvalid
		}
	default:
		return errReceiverStateInvalid
	}
	return nil
}

func deliveryReason(err error, result DeliveryResult) string {
	if err == nil && result.Retryable {
		return "receiver has pending work"
	}
	switch {
	case errors.Is(err, errReceiverIdentityMismatch):
		return errReceiverIdentityMismatch.Error()
	case errors.Is(err, errReceiverStateMissing):
		return errReceiverStateMissing.Error()
	case errors.Is(err, errReceiverStateInvalid):
		return errReceiverStateInvalid.Error()
	case errors.Is(err, errReceiverHTTPStatus):
		return errReceiverHTTPStatus.Error()
	case errors.Is(err, errInvalidDestination):
		return errInvalidDestination.Error()
	case errors.Is(err, errRequestFailed):
		return errRequestFailed.Error()
	case errors.Is(err, errResponseReadFailed):
		return errResponseReadFailed.Error()
	default:
		return errReceiverRejected.Error()
	}
}

func retryableHTTPStatus(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusTooEarly, http.StatusTooManyRequests,
		http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	default:
		return false
	}
}

func waitForRetry(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func deliveryError(endpoint string, result DeliveryResult, retryable bool, reason string) error {
	return &DeliveryError{
		FailureCode: result.FailureCode, OutcomeUnknown: result.OutcomeUnknown,
		Endpoint: endpoint, HTTPStatus: result.HTTPStatus, Status: result.Status,
		Attempts: result.Attempts, PendingProducts: result.PendingProducts, DeferredProducts: result.DeferredProducts,
		Retryable: retryable, Reason: reason,
	}
}

func safeEndpoint(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return "configured endpoint"
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	return parsed.String()
}

func safeToken(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 96 {
		value = value[:96]
	}
	var result strings.Builder
	for _, r := range value {
		if (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || strings.ContainsRune("._:-", r) {
			result.WriteRune(r)
		}
	}
	return result.String()
}

func runCommand(ctx context.Context, cfg Config, event Event) error {
	timeout, _ := time.ParseDuration(cfg.Timeout)
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(reqCtx, cfg.Command[0], cfg.Command[1:]...)
	body, _, err := encode(cfg, event)
	if err != nil {
		return err
	}
	cmd.Stdin = bytes.NewReader(body)
	cmd.Env = append(environmentWithout(os.Environ(), cfg.ProductSyncSecretEnv),
		"PATRIS_EXPORT_EVENT_TYPE="+event.Type,
		"PATRIS_EXPORT_EVENT_SOURCE="+event.Source,
		"PATRIS_EXPORT_EVENT_TIMESTAMP="+event.Timestamp,
		"PATRIS_EXPORT_EVENT_KEY_FIELD="+event.KeyField,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("send update command failed: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

func environmentWithout(environ []string, key string) []string {
	if strings.TrimSpace(key) == "" {
		return environ
	}
	filtered := make([]string, 0, len(environ))
	for _, entry := range environ {
		name, _, found := strings.Cut(entry, "=")
		if found && strings.EqualFold(name, key) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func encode(cfg Config, event Event) ([]byte, string, error) {
	if contract := selectedContract(cfg, event); cfg.Format == "json" && contract != nil {
		data, err := json.MarshalIndent(contract, "", "  ")
		if err != nil {
			return nil, "", err
		}
		return append(data, '\n'), "application/json; charset=utf-8", nil
	}
	if cfg.Mode == "full" || event.Type == "initial" {
		event.Changes = nil
	} else {
		event.Records = nil
	}
	if cfg.Format == "csv" {
		rows := event.Records
		if len(rows) == 0 && event.Changes != nil {
			rows = rowsFromChanges(event.Changes, event.KeyField)
		}
		data, err := recordsink.CSVBytes(rows, event.KeyField)
		return data, "text/csv; charset=utf-8", err
	}
	data, err := json.MarshalIndent(event, "", "  ")
	if err != nil {
		return nil, "", err
	}
	return append(data, '\n'), "application/json; charset=utf-8", nil
}

// EncodeProductSync prepares the ordinary canonical JSON body without sending.
func EncodeProductSync(cfg Config, event Event) ([]byte, error) {
	cfg = Normalize(cfg)
	contract := selectedContract(cfg, event)
	if cfg.Format != "json" || contract == nil || contract.Schema != canonical.ContractName || event.Raw {
		return nil, errInvalidDestination
	}
	data, _, err := encode(cfg, event)
	return data, err
}

// EncodeProductSyncWithCreationLink prepares the exact catalog bytes for a
// separately authorized creation-link admission. This performs no delivery.
// REST and command WebSocket must consume these bytes without re-encoding.
func EncodeProductSyncWithCreationLink(cfg Config, event Event, compactFrame string) ([]byte, error) {
	cfg = Normalize(cfg)
	contract := selectedContract(cfg, event)
	if cfg.Format != "json" || contract == nil || contract.Schema != canonical.ContractName || event.Raw {
		return nil, errInvalidDestination
	}
	quoted, err := quoteCreationLinkValue(compactFrame)
	if err != nil {
		return nil, err
	}
	// Copy extensions; never add the capability field to a viewer or shared
	// catalog contract, or reinterpret an opaque field from a remote source.
	newContract := *contract
	extensions := make(canonical.JSONExtensions)
	if contract.Extensions != nil {
		for key, value := range *contract.Extensions {
			extensions[key] = value
		}
	}
	if _, exists := extensions["creation_link"]; exists {
		return nil, errInvalidDestination
	}
	if _, exists := extensions["creation_link_v1"]; exists {
		return nil, errInvalidDestination
	}
	extensions["creation_link"] = quoted
	newContract.Extensions = &extensions
	if (cfg.Mode == "full" || event.Type == "initial") && event.SnapshotContract != nil {
		event.SnapshotContract = &newContract
	} else {
		event.Contract = &newContract
	}
	body, _, err := encode(cfg, event)
	return body, err
}

func quoteCreationLinkValue(value string) ([]byte, error) {
	const limit = 64 << 10
	if len(value) < 2 || len(value) > limit || value[0] != '{' || !utf8.ValidString(value) {
		return nil, errInvalidDestination
	}
	var compact bytes.Buffer
	if json.Compact(&compact, []byte(value)) != nil || compact.String() != value {
		return nil, errInvalidDestination
	}
	quoted, err := json.Marshal(value)
	if err != nil || len(quoted) > limit {
		return nil, errInvalidDestination
	}
	return quoted, nil
}

func selectedContract(cfg Config, event Event) *canonical.Envelope {
	if (cfg.Mode == "full" || event.Type == "initial") && event.SnapshotContract != nil {
		return event.SnapshotContract
	}
	return event.Contract
}

func rowsFromChanges(changes *recorddiff.ChangeSet, keyField string) []map[string]interface{} {
	if changes == nil {
		return nil
	}
	if strings.TrimSpace(keyField) == "" {
		keyField = changes.KeyField
	}
	if strings.TrimSpace(keyField) == "" {
		keyField = "Code"
	}

	rows := []map[string]interface{}{}
	for _, added := range changes.Added {
		row := copyRow(added)
		row["_change_type"] = "added"
		rows = append(rows, row)
	}
	for _, modified := range changes.Modified {
		row := copyRow(modified.Record)
		if len(row) == 0 {
			row = copyRow(modified.NewValues)
		}
		if _, exists := row[keyField]; !exists {
			row[keyField] = modified.Code
		}
		row["_change_type"] = "modified"
		if len(modified.ChangedFields) > 0 {
			row["_changed_fields"] = strings.Join(modified.ChangedFields, ",")
		}
		rows = append(rows, row)
	}
	for _, deleted := range changes.Deleted {
		rows = append(rows, map[string]interface{}{
			keyField:       deleted,
			"_change_type": "deleted",
		})
	}
	return rows
}

func copyRow(row map[string]interface{}) map[string]interface{} {
	copy := make(map[string]interface{}, len(row)+2)
	for key, value := range row {
		copy[key] = value
	}
	return copy
}
