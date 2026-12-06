# Canonical `kala.db` Product and Pricing Contract

`kala.db` uses the built-in `kala` dataset profile by default. The profile is
one stage inside `recordpipe.Build`; CLI exports, REST, WebSocket, webhooks,
XLSX, SQLite, and MySQL do not have separate transformation implementations.
Raw mode remains available for diagnostics.

## What the profile produces

The profile converts Patris text, preserves `Code` as a string, compacts
warehouses, and parses:

- the first numeric `Sharh1` slot as `partner_price_source` in IRR;
- the fourth numeric `Sharh1` slot as the foreign CNY unit price;
- grams and the remaining storage location from `Sharh2`;
- serial, unit, source sale/purchase prices, minimum stock, and selected
  warehouse stock;
- the product-specific shipping method and percentage markup;
- the configured trailing-digit rounding amount;
- `landed_price` with exact decimal arithmetic, CNY-first source selection,
  and one final nearest half-up round.

The formula produces IRT and selects the first route that can complete. A
strictly positive CNY value wins only when weight is strictly positive and an
enabled, assigned, non-domestic shipping method supplies a complete freight
pair alongside FX, markup, and rounding. Otherwise the strictly positive first
`Sharh1` slot (`partner_price_source`) is used in IRR when markup and rounding
are complete. That partner route is always emitted as `domestic` /
`خرید داخلی` with an explicit zero IRR/kg freight rate.

An optional final fallback may use positive Patris `FOROSH`
(`sale_price_source`) directly. It is disabled by default through
`use_sale_price_direct_fallback: false`. When explicitly enabled it applies no
freight, markup, or rounding and emits the same domestic zero-freight method.
The exact IRR amount is converted to the contract's IRT unit; a value that is
not exactly representable as a whole IRT integer fails closed. Freight is
applied only to the CNY route and may itself be quoted in CNY or IRR:

```text
if selected source is CNY:
  goods_IRT = foreign_CNY * IRT_per_CNY
  shipping_IRT = if shipping_currency == CNY
    then weight_g / 1000 * shipping_price_per_kg * IRT_per_CNY
    else weight_g / 1000 * shipping_price_per_kg / 10
  unrounded = (goods_IRT + shipping_IRT) * (1 + markup_percent / 100)
else if selected source is partner-price IRR:
  unrounded = partner_IRR / 10 * (1 + markup_percent / 100)
else if the explicit direct-sale fallback is enabled:
  final_price = sale_price_IRR / 10 exactly

for foreign or partner:
  final_price = nearest_half_up(unrounded, quantum = 10 ^ rounding_digits)
```

For example, `123,456 IRT` with `rounding_digits: 2` becomes `123,500 IRT`;
`123,449` becomes `123,400`, and the exact midpoint `123,450` rounds up.
Rounding digits must be an integer from 0 through 9. Omission means 0, preserving
whole-IRT rounding. An explicit null or an out-of-range value is preserved or
diagnosed and fails price calculation closed.

The reference fixture `24.5 CNY + 240 g at 120 CNY/kg`, with `30%` markup and
`29,000 IRT/CNY`, is `2,009,410 IRT` at zero rounding digits. A CNY freight quote and an equivalent IRR
quote produce the same final IRT amount; for example, `100 CNY/kg` at
`30,000 IRT/CNY` equals `30,000,000 IRR/kg`.

Missing or conflicting price, weight, shipping method, shipping price, markup,
or FX values omit `final_price` and add sorted machine-readable warnings. They
never become a destructive zero or a generated JSON `null`. Duplicate Codes are
quarantined from the contract.

Stock is not a pricing eligibility gate in the Patris transform. A product with
valid positive weight and price inputs retains its calculated price and exact
`total_stock` even when stock is zero or non-positive. The canonical envelope
carries that state unchanged; receiver-owned creation policy decides whether
an out-of-stock product is queued and is never encoded as Patris transport
policy.

Raw `Sharh1`, `Sharh2`, `FOROSH`, `KHARYD`, `Kharyd_E`, `ALLANBAR`, and
`ANBAR*` keys never cross the `patris.product-sync` boundary. The first
`Sharh1` slot is exposed independently as `partner_price_source`; `FOROSH`
remains the distinct `sale_price_source`. `KHARYD` is purchase cost, while
`Kharyd_E` is an internal purchase estimate and is not a selling-price source.

The wire boundary is sparse. A key that was never received or derived from a
real value is omitted from JSON and from the union of CSV/XLSX/SQL columns. A
JSON `null` is emitted only when the source or pricing reference explicitly
supplied `null`; it is never shorthand for missing, unavailable, invalid, or
unparseable data. Pricing, formula, and shipping-method keys are emitted only
when static pricing is explicitly populated or a remote pricing endpoint is
configured. Product rows use `shipping_method_id`, `shipping_price_per_kg`,
and `shipping_price_per_kg_currency`. Catalog methods use `id`, `price_per_kg`,
and `currency`. The amount and currency keys are one required pair: both are
present or both are omitted. Currency values are the uppercase tokens `CNY`
and `IRR`; no inferred default or alternate field name is accepted.

The selected usable source is carried as an all-or-omitted trio:
`price_source_amount`, `price_source_currency`, and `price_source_kind`.
`price_source_kind` is `foreign_price` with `CNY`, `partner_price` with `IRR`,
or the explicitly enabled `sale_price_direct` with `IRR`. Non-positive raw
facts remain distinguishable from omission and null, but never populate the
selected trio. Calculated foreign and partner routes carry
`price_rounding_digits` and the fixed
`price_rounding_mode: nearest_half_up`; the unmodified direct-sale route omits
markup and rounding fields.

This is a living integration standard. The current field set and routes are the
only supported shape; producers and consumers change together.
Unknown fields fail closed rather than selecting a compatibility branch. See
[`INTEGRATION-STANDARD.md`](INTEGRATION-STANDARD.md) for the maintenance policy.

## Offline/static pricing

Static mode is the standalone default. It works without WordPress or a network:

```json
{
  "canonical": {
    "enabled": true,
    "source_id": "patris-office",
    "profiles": {
      "kala.db": {"type": "kala"}
    },
    "pricing": {
      "mode": "static",
      "use_sale_price_direct_fallback": false,
      "static": {
        "revision": "office-rates-2026-07-16",
        "cny_to_irt": 29000,
        "rounding_digits": 2,
        "currency_effective_date": "2026-07-16",
        "selected_warehouses": ["1", "2", "6"],
        "shipping_methods": [
          {"id": "air_express", "enabled": true, "price_per_kg": 120, "currency": "CNY"}
        ],
        "assignments": {
          "113007045": {
            "shipping_method_id": "air_express",
            "profit_percent": 30
          }
        }
      }
    }
  }
}
```

Every configured shipping method requires an explicit currency selection. For
an IRR quote, the same method entry can instead use
`{"price_per_kg": 22000000, "currency": "IRR"}`. Missing or unsupported
currency values omit the flattened shipping pair and add warnings rather than
guessing a unit. The reserved `domestic` method is the sole exception that
accepts and emits `{"price_per_kg": 0, "currency": "IRR"}`; foreign CNY
pricing cannot select it.

## Digitalogic provider

Digitalogic mode reads, but does not mutate:

- `GET /wp-json/digitalogic/integration/catalog` for FX, selected warehouses,
  and shipping methods;
- `POST /wp-json/digitalogic/integration/pricing-assignments/batch` for ordered
  assignment prefetches of at most 500 unique Codes;
- `GET /wp-json/digitalogic/integration/products/by-code/{code}/pricing` for an
  exact Code/SKU lookup, including an explicitly retryable per-Code batch
  result.

Canonical transform collects unique, non-quarantined Codes before its normal
per-record resolution, divides them into deterministic request-order pages,
and prefetches those pages with a bounded worker pool. The default
`batch_concurrency: 2` permits two batch requests at once and the hard maximum
is four. Results may arrive out of order, but they are validated and merged in
their original page order before entering the existing bounded assignment LRU.
A terminal page failure cancels its in-flight siblings and fails the entire
prefetch closed without exposing remote response bodies.

A transform-scoped result barrier also retains only that run's unique Codes
and releases each outcome as the row resolves, so a deliberately small
`max_entries` cannot evict current-run successes or diagnostics and recreate
single-Code N+1 requests. It does not create a second pricing client or
transformation path. With the default `batch_size: 500`,
`batch_concurrency: 2`, and `max_entries: 2048`, a cold 1,002-Code catalog
performs exactly three batch POSTs plus one catalog GET, performs at most two
batch POSTs concurrently, and performs zero single-Code requests. Duplicate
source Codes remain quarantined before prefetch.

All chunks are staged before one atomic cache commit. Every chunk must carry
the same non-empty default-markup revision and the same schema, configured
state, source, type, and exact value; a mismatch discards every staged result.
Batch successes consume the minimal assignment projection and preserve the
exact decimal together with its `profit_percent_source`. Pricing decimals must
be quoted, canonical base-10 strings with at most 12 fractional digits;
unquoted numbers, exponent notation, redundant formatting, and over-scale
values fail closed. A `global_default` value must exactly match the shared
default snapshot.

Outbound delivery uses only the dedicated `/patris/product-sync` receiver. It
validates the current `patris.product-sync` shape, merges update envelopes,
honours `deleted_codes`, and deduplicates `event_id`. Do not point canonical
delivery at `/patris/push` or another full-replacement parser.

Credentials are read from named environment variables; secret values are not
stored in the Patris config:

```json
{
  "canonical": {
    "enabled": true,
    "profiles": {"kala.db": {"type": "kala"}},
    "pricing": {
      "mode": "digitalogic",
      "digitalogic": {
        "base_url": "https://digitalogic.ir/wp-json/digitalogic",
        "bearer_token_env": "DIGITALOGIC_PRICING_READ_TOKEN",
        "batch_assignment_path": "integration/pricing-assignments/batch",
        "batch_size": 500,
        "batch_concurrency": 2,
        "fresh_for": "5m",
        "max_stale": "1h",
        "timeout": "60s",
        "max_entries": 2048,
        "max_concurrency": 8,
        "max_response_bytes": 2097152
      }
    }
  }
}
```

```powershell
$env:DIGITALOGIC_PRICING_READ_TOKEN = "..."
$env:PATRIS_EXPORT_PRICING_TIMEOUT = "60s"
$env:PATRIS_EXPORT_PRICING_BATCH_SIZE = "500"
$env:PATRIS_EXPORT_PRICING_BATCH_CONCURRENCY = "2"
$env:PATRIS_EXPORT_USE_SALE_PRICE_DIRECT_FALLBACK = "false"
patris-export serve C:\Patris\data4\kala.db
```

`PATRIS_EXPORT_PRICING_TIMEOUT`, `PATRIS_EXPORT_PRICING_BATCH_SIZE`, and
`PATRIS_EXPORT_PRICING_BATCH_CONCURRENCY` override the same normalized
Digitalogic provider used by file configuration.
`PATRIS_EXPORT_USE_SALE_PRICE_DIRECT_FALLBACK` explicitly controls the final
direct-sale route and defaults to false. Batch size is capped at the endpoint
maximum of 500 and concurrency is capped at four. The HTTP timeout defaults to
60 seconds and is normalized to the inclusive range from 100 milliseconds
through 80 seconds. Canonical HTTP routes add at most five seconds of
cooperative-cancellation grace to a normalized Digitalogic timeout, so the
configured pricing phase retains an 85-second hard request ceiling.
For a 939-Code projection, the default settings issue two 500-or-smaller pages
concurrently instead of waiting for them sequentially.

Pricing catalog and assignment-prefetch cache fills are serialized with
context-aware gates. A request waiting behind another projection stops at its
own cancellation or deadline and does not start another remote page after that
deadline. Enabled canonical product-sync delivery always materializes a startup
catch-up snapshot under the same canonical request ceiling. The legacy
`send_updates.initial` switch still controls non-canonical webhook startup
payloads, but cannot disable the canonical catch-up boundary: doing so could
strand revisions written while this process was down.

Canonical product-sync delivery is also protected by a persistent outbox next
to the active config file (`<config>.source-delivery-outbox.json`). The outbox
stores at most the exact active event and one coalesced latest full snapshot.
It is written atomically before the watcher baseline advances. A definitive
transient failure may retry the exact event, but an uncertain HTTP outcome never
repeats the write directly. It first calls the receiver's authenticated
`POST /wp-json/digitalogic/patris/product-sync/receipt` endpoint with only the
exact event, source identity, and canonical `generated_at`. Receipt schema
`digitalogic.product-sync-receipt.v2` echoes all three values exactly.
`applied` and `superseded` acknowledge the event, `pending` continues receipt
polling, and only an exact `not_found` authorizes one controlled write. For a
safely inferred `superseded` result, the receiver must have durable proof that
a strictly newer complete snapshot for the same source and dataset was accepted;
sender-local time comparison or an unrelated high-water mark is not proof. For a
saturated receiver history, `not_found` is authoritative only when the
requested `generated_at` is strictly newer than the receiver's durable
per-source accepted high-water. Equal, older, unreasonably future-dated,
unavailable, malformed, mismatched, or otherwise history-inconclusive probes
remain pending without replaying the mutation.
The outbox persists the exact contract identity chosen by the transport. In
`full` mode and for initial deliveries this is the snapshot contract, even when
the in-memory event also carries a delta contract. Restart migration derives
and persists that same transmitted identity before any receipt probe or write.

Catalog delivery is event-driven and has no recurring reconciliation timer or
remote polling path. The watcher subscribes to the local database directory and
maps primary database writes, replacements, and related Paradox/SQLite
companion-file changes back to the configured source. A startup signal always
queues a bounded complete canonical catch-up snapshot. An operating-system
watch-queue overflow also queues a complete recovery snapshot, even if the
primary file hash did not change. Normal source events emit exact product-code
deltas; concurrent events coalesce behind the active outbox entry as one latest
complete snapshot.

The watcher acknowledges a source hash only after the outbox has atomically
persisted the corresponding event. A process exit before that boundary leaves
the revision discoverable at startup; a process exit after it leaves the event
in the durable outbox. `GET /api/status` exposes
`source_delivery_outbox.delivery_mode: event_driven`,
`scheduled_reconciliation: false`, pending/coalesced state, the current event
identity/state, and probe and delivery attempt counts. A healthy steady state is
`pending: false`. While an active event blocks a coalesced newer snapshot,
`source_delivery_outbox.coalesced_latest` exposes only that queued event's
state, attempts, exact event/source/generated identity, and no product payload.
It is diagnostic evidence, not authorization to replay or discard an event.
The allowlisted receiver response
`digitalogic_product_sync_receipt_history_inconclusive` is reported as the safe
`failure_code: receipt_history_inconclusive`; other HTTP bodies remain the
generic `receipt_probe_failed` and are never reflected into status.
Receiver-side catalog/materialization checks remain the downstream acceptance
proof.

Transport completion is separate from catalog completeness. Digitalogic must
still assign a shipping method to the intended product rows and configure a
global or product-specific percentage markup before those rows can expose a
final price. Missing assignments remain explicit fail-closed warnings; Patris
does not invent shipping or markup defaults.

Only HTTPS is accepted remotely; plain HTTP is limited to loopback. Provider
paths must stay relative and on the configured origin, redirects are refused,
request/response bodies, assignment LRU, and diagnostic LRU are bounded,
configured credential environment variables must be populated, and cached
values are usable only inside `max_stale`. One `bearer_token_env` supplies the
same read token to the exact integration-catalog GET and assignment-batch POST;
the batch request otherwise reuses the existing HTTP client, timeout, TLS
rules, redirect policy, and response limit. The batch endpoint is required for
canonical transforms. A missing endpoint, authentication or transport failure,
oversized response, unknown field, malformed schema, changed result order/Code,
or inconsistent result count fails closed for that freshness window. Fresh
fail-closed diagnostics are
honored by later prefetch runs, including when the per-Code diagnostic LRU is
smaller than a transform, so repeated transforms do not hammer a failing batch
route. Typed not-found and ambiguous-Code results are cached as authoritative
empty assignments, never retried through a different lookup path. Only a
per-Code server error explicitly marked `retryable: true` with a 5xx status may
use the current exact-Code endpoint. Cached stale assignments may
still be used only within `max_stale`, with explicit warnings; recent catalog
failures are also backed off for the freshness window so an outage cannot
recreate an N+1 catalog storm.
Static/standalone mode implements no prefetch capability and makes no remote
requests.

The dedicated pricing-input bearer should authorize only the catalog, batch,
and exact-Code read routes, never a write route. Do not reuse a product-sync
write secret. Patris accepts only the current integration-catalog document kind,
an `IRT` local currency, and the current `landed_price` formula. The CNY price
path additionally requires a valid CNY-to-IRT rate, strictly positive weight,
an enabled non-domestic method, and a freight pair. The partner-price path uses
the positive first `Sharh1` slot in IRR with markup and rounding, forces
domestic zero freight, and does not require FX or weight. The optional direct
`FOROSH` route remains off unless explicitly enabled. A document-kind,
local-currency, or formula mismatch omits `final_price` and adds explicit
warnings.

## Transport contract

Canonical JSON and JSON webhooks use the current `patris.product-sync` shape.
Retired shapes and compatibility negotiation are not accepted. Category and
exclusion projections are part of the current shape without exposing raw Patris
fields.

`event_id` covers the validated `generated_at` value as well as the sorted
record hashes and tombstones. Identical content generated at a later time is a
new ordered occurrence, so a receiver can advance its watermark without
allowing an older changed event through afterward.

The server exposes this envelope at `GET /api/product-sync`. The viewer-facing
`GET /api/records` endpoint remains a Code-keyed collection of canonical
product rows; `GET /api/categories` returns the separately keyed category
hierarchy. Envelope metadata never appears as table rows. The viewer presents
both projections through one Products/Categories segmented control and reuses
the same table, filtering, column, context-menu, accessibility, and RTL logic.

![Products and categories in the shared catalog viewer](screenshots/catalog-products-categories.png)

![Canonical landed-pricing row in the records viewer](screenshots/canonical-product-sync-viewer.png)

Cross-project contract verification uses the entirely synthetic two-product
fixture at `testdata/patris-product-sync.synthetic.json`; production
exports and catalog values must never be committed as golden fixtures.

```json
{
  "schema": "patris.product-sync",
  "event_type": "snapshot",
  "event_id": "sha256:...",
  "local_currency": "IRT",
  "formula_id": "landed_price",
  "source": {
    "id": "patris-office",
    "dataset": "kala.db",
    "revision": "sha256:..."
  },
  "generated_at": "2026-07-16T08:00:00Z",
  "products": [
    {
      "product_code": "113007045",
      "category_code": "113007",
      "foreign_currency": "CNY",
      "foreign_price": 24.5,
      "partner_price_source": 1000,
      "weight_grams": 240,
      "shipping_method_id": "air_express",
      "shipping_price_per_kg": 120,
      "shipping_price_per_kg_currency": "CNY",
      "markup_percent": 30,
      "irt_per_cny": 29000,
      "price_source_amount": 24.5,
      "price_source_currency": "CNY",
      "price_source_kind": "foreign_price",
      "price_rounding_digits": 2,
      "price_rounding_mode": "nearest_half_up",
      "final_price": 2009400,
      "record_hash": "sha256:...",
      "warnings": []
    }
  ],
  "categories": [
    {
      "category_code": "113",
      "name": "Modules",
      "parent_code": "",
      "depth": 1,
      "warnings": [],
      "record_hash": "sha256:..."
    },
    {
      "category_code": "113007",
      "name": "Development modules",
      "parent_code": "113",
      "depth": 2,
      "warnings": [],
      "record_hash": "sha256:..."
    }
  ],
  "excluded_codes": ["999010"],
  "quarantined_codes": [],
  "warnings": []
}
```

Product `category_code` is the longest supplied structural prefix (the
six-digit category is preferred over its three-digit parent). Partial extracts
without hierarchy rows keep the product and use an empty category code rather
than guessing. Category hashes cover code, name, parent, depth, and warnings;
category and exclusion changes participate in source revisions and event IDs.
Exact reserved accounting/service codes are excluded before classification,
and ambiguous numeric shapes, duplicates, or signal-bearing parent conflicts
are quarantined.

Record hashes and source revisions are stable over unchanged values. Event IDs
are deterministic for one occurrence and include its validated `generated_at`
wire value. Retries therefore reuse one envelope byte-for-byte, while a later
same-content occurrence receives a new ordered identity. Incremental events
contain complete changed products and deleted-Code tombstones such as
`{"product_code":"113007045","deleted":true}`.
Quarantined duplicate Codes are never tombstones: update diffs and SQL snapshot
reconciliation preserve the last known good downstream value until ambiguity
is resolved.

WebSocket messages retain their existing `added`/`modified`/`deleted` fields
and include the same living contract under `contract`. CSV and XLSX preserve
exact decimal lexemes. XLSX writes decimals that round-trip through Excel's
numeric representation as numeric cells and keeps longer precision as text
rather than silently changing it. Code is always text. Its frozen, filtered
Records sheet uses deterministic canonical columns, and its allowlisted
Metadata sheet carries the schema/formula/source revision/generated time and
normalized warnings without credentials, local paths, or raw Patris fields.
MySQL uses exact `DECIMAL` columns; SQLite declares
canonical decimal inputs as `DECIMAL_TEXT` so its numeric affinity cannot
silently coerce them through binary floating point. Final IRT prices remain
integers. Both SQL sinks add newly introduced columns on later exports.

![Accessible canonical XLSX download action](screenshots/canonical-xlsx-export-menu.png)

For direct delivery to a receiver, use the existing HTTP update sink with
`require_contract: true`, the dedicated `/patris/product-sync` endpoint, and a
`product_sync_secret_env` reference. The secret value is read from that named
environment variable at request time and sent only in
`X-Patris-Product-Sync-Secret`; it is not copied into persisted config or
delivery logs or inherited by an optional command sink. Custom header names
ending in `product-sync-secret` are rejected so a retired header cannot retain
or transmit a persisted credential. Remote secret-bearing destinations require
HTTPS. The sink preserves the canonical `X-Patris-*`
identity headers and uses contract `source.id` instead of the local database
path for `X-Patris-Source`. It parses the WordPress REST response, surfaces
apply state, and can retry the identical event when the receiver reports
partial/pending work. See
[`docs/examples/export-transform-send.md`](examples/export-transform-send.md)
for the complete configuration and retry policy.

The generic mapping pipeline remains available for datasets without a selected
profile. The canonical contract intentionally has fixed field names. To inspect
pxlib rows use `--raw`; to use generic mapping for `kala.db`, explicitly set
`PATRIS_EXPORT_CANONICAL=0`.

## Operator onboarding and delivery states

A **Snapshot** is a point-in-time product projection for one source and dataset, not a backup of the Paradox database or a diff of the storefront. It carries the rows eligible for sync, a separate list of quarantined codes, a generation time, and an event identity. Use an initial Snapshot to establish the baseline, and a complete Snapshot to reconcile missing/out-of-order updates. A **Delta** represents only changes: do not skip a Delta chain without a compatible newer Snapshot. Stock is the selected-warehouse sum; a visible warehouse edit is not itself proof this sum changed.

```mermaid
flowchart LR
  A["Paradox product/warehouse data"] --> B["Watcher → stable read → canonical projection"]
  B --> C["Snapshot or Delta"]
  C --> D["Persistent outbox: active + latest"]
  D --> E["WordPress receiver"]
  E --> F["WooCommerce apply / deferred / quarantine"]
  E -->|"Exact receipt"| D
  F --> G["Storefront readback"]
```

| State | Meaning | Operator next step |
|---|---|---|
| `latest / pending` | New candidate, not necessarily sent. | Check its attempt count and whether `active` occupies the delivery slot. |
| `active / outcome_unknown` | An earlier write may have reached the receiver. | Match the exact transmitted ID, source identity and timestamp. Use a receipt, not a replay. |
| `receipt_history_inconclusive` | Receiver has insufficient bounded history to prove delivery or supersession. This is not a negative acknowledgement. | Inspect the receiver high-water and newest accepted Snapshot. Record any quarantine, deferred work or missing proof. Escalate rather than clearing the outbox. |
| `applied` or `superseded` | Exact outcome, or proof a newer accepted complete Snapshot made the old event obsolete. | Verify the relevant SKU in WooCommerce and the storefront. Superseded is not proof the old event ever applied. |

Read the local canonical projection at `GET /api/product-sync` on the configured listener. Compare `products[].product_code`, `total_stock`, `warehouse_stock`, `quarantined_codes`, and `warnings`. Inspect the persisted JSON beside the active config: `<config>.source-delivery-outbox.json`. Inspect both slots and use `transmitted_contract` for the event actually sent; it can differ from the original in-memory event. Do not copy config secrets, full inventories, or delivery payloads into a public issue.

**Quarantine is per product code.** If the source cannot choose one trustworthy record (for example it sees conflicting rows for the same Code), the projection flags the Code instead of publishing a guessed value or deletion. The receiver can preserve its last good row. Compare the source warning to the receiver record and resolve the source ambiguity; do not zero the stock.

**Target behavior, not a claim about the deployed sender:** coalesce unsent state to the newest valid complete Snapshot; keep unknown old writes in a durable, receipt-only journal rather than blocking fresh delivery indefinitely. A safe implementation requires receiver-side fencing against older writes, atomic state transition, preservation of quarantined rows, bounded retries, and per-SKU apply/readback. If only Deltas are available, preserve the chain or generate a complete Snapshot first.
