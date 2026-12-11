# Product creation capture (producer only)

Patris Export can record the first time an eligible Product Code is observed
after it has established a baseline. This is a source observation, not proof
that another system created a product or that the source has a creation date.
It does not treat the viewer's added rows, a manually dispatched snapshot, a
stock change, a price change, or a replacement catalog snapshot as a creation.

## Configuration and operation

Keep `send_updates.capture_product_creations` off unless qualifying this lane.
To capture on an isolated instance, set it to `true` in the existing authenticated
canonical `send_updates` configuration. An explicit stable `canonical.source_id`,
canonical hashes, the file watcher and the existing durable authenticated catalog
delivery configuration are required. Changing the option or source ID requires
a restart. There is no HTTP endpoint for this journal and this option does not
deliver to n8n or any notification provider.

1. The first complete, verified watcher snapshot silently seeds existing codes,
   including categories, exclusions and quarantines. Resolving a protected code
   later cannot turn it into a fresh creation.
2. Subsequent watcher observations, including restart/overflow catch-up, record
   newly observed exact product codes before the watcher can advance its catalog
   baseline. A deleted/reappearing code does not become new again.
   If a manual refresh advances the catalog baseline first, the real watcher
   still records discovery without enqueueing another catalog delivery.
3. Creation metadata is not coalesced with the active/latest catalog delivery
   slots. A failure writing the journal is surfaced, not silently skipped. A
   subsequent failure writing the catalog outbox does not duplicate a creation
   if the observation is retried.

The journal is the source outbox path with `.product-creations.json` appended.
Its snapshot of lifetimes and events is replaced atomically. Keep it private and
back it up with the existing outbox. Its namespace is bound to the exact source
ID and dataset; do not use it for another company or reset it to clear a pending
item. Binaries without this capture feature ignore the companion file and can
still open the existing catalog outbox. A corrupt journal, including duplicate
JSON keys, case-folded aliases for schema fields, or malformed Unicode, fails
closed when capture is enabled. No rejected journal is rewritten. The journal
has a size bound and no automatic eviction; observe the bound before
qualifying a large dataset. If the source itself misses an intermediate product
before it reaches any complete watcher snapshot, capture cannot reconstruct it.

The release candidate uses `patris.source-product-creations/v2` for this
companion file. If an earlier draft wrote a `v1` journal with prefixed IDs,
capture startup fails with `source_product_creations_legacy_prefixed_ids`.
It does not rewrite, strip prefixes, reset the baseline, or modify the catalog
outbox. Preserve the file and keep this opt-in feature disabled until that
journal is reconciled; with capture disabled, ordinary catalog delivery can
continue without opening it.

## Identity and acceptance

The journal stores `event_id`, `source_revision`, `snapshot_event_id`, and
`source_observed_at` against the exact Product Code in the source/dataset scope.
It does not copy names, prices, stock, categories as product events, or order
data. The `product.created` ID is exactly 64 lowercase SHA-256 hex characters,
without a prefix. Hash the UTF-8 bytes from Go's `encoding/json` encoding of
`["product.created", source_id, dataset, product_code]` as a JSON string array.
This changes only the draft creation ID representation; `source_revision` and
`snapshot_event_id` retain their existing formats. See the [shared identity
vectors](../testdata/product-creation-identity-vectors.json) for exact tuple bytes,
including leading zeros and Unicode/escape handling. Consumers should preserve
the producer ID verbatim, not recompute or normalize it. Revision and timestamp
are evidence and do not change the ID; Product Code is never converted to a
number. The snapshot ID is evidence at capture, not a promise that that exact
coalescible snapshot reached the receiver.

The existing status response adds only `baseline_seeded` and `captured_count`
under `source_delivery_outbox.product_creation_capture` when enabled. Captured
does not mean a WooCommerce product was read back, queued to Codex, admitted by
the broker, or accepted by a notification provider. These are separate receipts.
Use the existing materializer and after-commit bridge for those downstream steps;
do not create a second WooCommerce product from this journal or publish a shell.

## Lifecycle handoff (source and fixtures only)

The legacy `/ws` `initial` and `update` frames are viewer snapshots/diffs, not
creation signals. A client asking for the reserved `patris.lifecycle`
subprotocol is rejected before receiving any viewer data. Connectors must
require a positive, authenticated creation capability; absence or rejection
must not fall back to `added`. A future WebSocket wake is not admission or
acknowledgement; the consumer must use the existing journal and exactly bound
receipts for durable delivery and recovery.

Ordinary startup still uses capture-only `v2`, and no config setting installs a
lifecycle transport. The reserved WordPress Events adapter owns authentication,
signing, recipient capabilities, and transport admission. There is no Patris
broker URL, new credential, direct provider call, or added server route. An
explicitly bound receiver scope enables a `v3` journal in source fixtures. The
bound runner scans that journal on startup and wakes after new entries are
durably written. Both `NextAt` and the exact operation reservation live in the
journal; coalesced or lost wakes, viewer reconnects and an empty catalog queue
are not delivery state. Unbound and capture-only setups do not start a runner.
`v3` stores
the exact UTF-8 event bytes (as base64) and their SHA-256 in the **same atomic
write** as the newly seen Code. The `occurred_at` value is the local journal
commit timestamp, not an asserted native database creation time; the original
watcher observation is stored separately. Without authoritative Woo mapping,
`product_id` and `public_url` are null. A retry or Woo mapping must not rewrite
the frozen event to add either field or change its notification channel list.

A binding explicitly implementing the protected creation-link handoff uses a
separate `v4` journal, retaining the exact capture snapshot generation string
and original product `record_hash` in the same commit as the creation event.
The worker passes the closed per-row `creation_link_v1` item to that binding
on both admit and status, without rebuilding the original lifecycle bytes.
A coalesced catalog may have a different revision; an edited row may have a
different hash. Neither can replace the original witness. Existing journals
without the witness are held as-is if opened with this binding; rollback must
not replace or downgrade the journal. Ordinary startup is still unbound.
The per-row item is not proof of the first **transmitted** catalog body or
receiver commit. The protected adapter still needs to pin that body's exact
hash, coverage and independent typed receipt before enabling a live effect.

The source step accepts only an exact HTTP 202 admission receipt or an exact
HTTP 200 status receipt for the original ID and byte hash. A timeout, generic
success, invalid response, or failed receipt write leaves a status probe due;
before calling the transport the source durably records the attempt. A retry
after ambiguity is allowed only if the existing authenticated adapter supplies
a status absence proof matching the bound receiver scope, exact ID, and original
byte hash. Generic 404, disabled routes, and otherwise unmatched proof do not count. The source
limits each event to three admission attempts and six status probes, backs off
between attempts, and holds conflicts or exhausted events. Each call receives a
five-second context deadline. `committed` records broker admission only; it is not
proof of Woo materialization, a Codex wake, or provider delivery.

When WordPress command WebSocket is configured for product-sync, it is a
separate authenticated transport, not this viewer `/ws`. Its `data.json`
string carries the exact original UTF-8 body, including any independently
qualified opaque creation-link field. Inputs that would be replaced while
encoding the string are rejected before transport. Any future route binding
must qualify both HTTPS and this command path against the same consumed-body
hash and typed, scoped receipt; a legacy successful catalog result does not
authorize lifecycle admission.

There is no automatic conversion from a `v1` or `v2` capture journal to `v3`,
rebaselining, or rebinding to a new receiver scope. Keep existing files for
explicit reconciliation. To roll back a build with a `v3` journal, keep that
journal and disable capture so the legacy binary can continue catalog delivery;
only the reviewed same-scope adapter can resume the `v3` record. The original
catalog outbox format and pending events are unaffected.

This feature does not infer a Patris order/invoice or synthesize one from
recent-sales aggregates. Keep WooCommerce and Patris order identities separate;
Patris order/invoice emission requires its own authoritative source mapping.

### Reserved catalog input (source fixture only)

The fixture preparer uses the ordinary updateout encoder to produce one exact
input body with the opaque `creation_link_v1` string. Its scope/revision/time
describe the selected catalog input, not necessarily the earlier capture.
Only the exact first row hash can be framed. Missing or changed rows are not
represented as a new creation; a changed present row or ninth required row keeps
its required bit when there is no corresponding frame item.

The fixture can reserve that frame for the existing fresh active outbox slot.
The same atomic v4 journal write stores the exact typed status selector once
and links each included first observation to it. A storage failure returns no
body; restart or a newer coalesced latest slot keeps the original selector and
never supplies a second write. The selector hashes the actual encoded body,
including the sidecar, not the WebSocket wrapper or the status request itself.
This is a pre-send reservation, **not** a transport receipt. Ordinary receipt
probes, their limits, and production legacy journals and senders are unchanged.
Runtime wiring must qualify the private capability, exclusive active attempt,
anchored typed status and the Woo transaction before it can call this reservation
and transmit the preserved bytes. A generic status does not authorize replay.

For an explicitly enrolled issuer, the local witness projection only reads
the exact Code/event pair in this reserved scope. It is not a public route and
never substitutes current catalog or Woo data for the first capture. The typed
status client uses the existing authenticated `/product-sync/receipt` endpoint
for either catalog input transport. Positive status must match the stored
selector, sender coverage, enrolled namespace, every original item and native
marker. Legacy generic responses and unavailable or malformed outcomes give no
authority to repeat a write. Neither read path is installed by the ordinary
catalog runner; both still need the single owned and qualified runtime binding.

For witness admission, the V4 worker waits for the durable original catalog
reservation, bound to the exact configured destination. A reservation from
before destination binding, or a V4 event without original facts, remains held;
later catalog data cannot fill it in. The first-observation whitelist contains
only an approved plain title, unit and verified gram weight when available; it
does not copy any stock, prices, private source row, supplier or Woo claim.

`digitalogic.patris-creation-witness.v1` is the separately pinned pre-write
packet for the already authenticated and explicitly enrolled receiver. It carries
the exact thirteen-field witness, original immutable admission wrapper and
the allowlisted first facts. The typed status member
`creation_link_witness_status_v1` on the existing receipt route keeps the
original catalog tuple and both exact raw packet hashes. A native positive
witness receipt is evidence of custody for the protected floor, never evidence
of Woo commit, Telegram delivery, or permission to replay. An uncertain V4
attempt permits only status; a different destination, later row or generic
status cannot authorize a second write. Source tests and Go-generated fixture
vectors intentionally do not install the transport or enable this runtime.
