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

## Protected WordPress lifecycle handoff

The legacy `/ws` `initial` and `update` frames are viewer snapshots/diffs, not
creation signals. The optional [protected `patris.lifecycle` stream](PRODUCT-CREATION-STREAM.md)
exposes V4 first captures directly to one machine consumer independently of
per-product WordPress catalog commits. It never gives viewer snapshots or
viewer command access. Connectors must require positive authenticated
subprotocol negotiation and never substitute viewer `added`. The catalog
write and its authoritative Woo receipt remain a separate lane.

Ordinary startup leaves the lifecycle transport off; capture alone still uses
`v2`. The WordPress Events adapter owns authentication,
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
The worker passes the closed per-row `creation_link` item to that binding
on both admit and status, without rebuilding the original lifecycle bytes.
A coalesced catalog may have a different revision; an edited row may have a
different hash. Neither can replace the original witness. Existing journals
without the witness are held as-is if opened with this binding; rollback must
not replace or downgrade the journal. Startup is unbound unless explicitly
enrolled as described below.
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

### Reserved catalog input

The preparer uses the ordinary updateout encoder to produce one exact
input body with the opaque `creation_link` string. Its scope/revision/time
describe the selected catalog input, not necessarily the earlier capture.
Only the exact first row hash can be framed. Missing or changed rows are not
represented as a new creation; a changed present row or ninth required row keeps
its required bit when there is no corresponding frame item.

The worker reserves that frame for the existing fresh active outbox slot.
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
authority to repeat a write. Both reads are made by the existing catalog
runner only when the protected runtime is explicitly bound.

The current catalog and receipt members are `creation_link` and
`creation_link_receipt`. A previously reserved legacy selector can use only
its byte-exact historical status readback and matching historical receipt
member; it cannot start a new witness or catalog write. A pending
continuation part with a historical body hash is not reminted. Mixed old and
current aliases are ambiguous and rejected. Opaque frame schema identifiers,
hash domains, and original event bytes did not change.

For witness admission, the V4 worker waits for the durable original catalog
reservation, bound to the exact configured destination. A reservation from
before destination binding, or a V4 event without original facts, remains held;
later catalog data cannot fill it in. The first-observation whitelist contains
only an approved plain title, unit and verified gram weight when available; it
does not copy any stock, prices, private source row, supplier or Woo claim.

`digitalogic.patris-creation-witness.v1` is the separately pinned pre-write
packet for the already authenticated and explicitly enrolled receiver. Its
`creation_link_witness` member carries
the exact thirteen-field witness, original immutable admission wrapper and
the allowlisted first facts. The typed status member
`creation_link_witness_status` on the existing receipt route keeps the
original catalog tuple and both exact raw packet hashes. A native positive
witness receipt is evidence of custody for the protected floor, never evidence
of Woo commit, Telegram delivery, or permission to replay. An uncertain V4
attempt permits only status; a different destination, later row or generic
status cannot authorize a second write.

### Enrollment, status and recovery

Enable only after a coordinated WordPress/Patris rollout. No additional URL,
credential, queue, browser WebSocket topic or provider API is introduced.

1. With capture off and the ordinary outbox reconciled, obtain a fresh fully
   applied **full snapshot** receipt from the enrolled WordPress site. The
   existing authenticated loopback refresh-and-wait path without a Product Code
   submits a freshly built full canonical snapshot; its response alone is not
   enrollment evidence. Publisher must independently confirm the current last
   snapshot's original input event ID, revision, generation time and zero
   pending/deferred rows. Never replay a previous snapshot for enrollment.
2. The WordPress publisher enrolls one receiver namespace, source and dataset
   against that exact snapshot. In the private Patris configuration set
   `send_updates.capture_product_creations`, `send_updates.require_contract`
   and `send_updates.creation_link.enabled` to `true`. Set the latter object's
   `source_id`, `dataset`, `receiver_namespace`, and `baseline` with keys
   `event_id`, `revision`, `generated_at` to the enrollment values. Use the
   existing source-secret environment reference and distinct existing
   Digitalogic owner-read bearer reference. Do not copy secret values into the
   configuration, documentation or logs. Continue using the canonical,
   non-raw watched database and same HTTPS pricing/catalog origin. The existing
   command WSS writes are selected if configured on the same origin; both
   typed status queries remain on the existing authenticated HTTPS `/receipt`.
3. Use the normal managed launcher. Scope/destination changes require a restart;
   a protected active entry refuses an unbound start. First observation must
   match the enrolled snapshot revision and original identity at the enrolled
   generation time, seeds existing identities silently,
   and does not send the enrolled snapshot again. If it differs, hold the
   proposed cut and reconcile the publisher's receipt and actual source; do not
   erase or reseed a journal. With capture enabled, an authenticated manual
   refresh-and-wait cannot send unseen or unconfirmed product identities. An
   ordinary viewer refresh is presentation-only in this mode. A real file
   observation can still enqueue a protected input when the viewer delta is
   empty; a viewer refresh cannot consume the first creation.
4. The worker admits each exact pre-write witness, then sends one separately
   reserved catalog body. A lost or ambiguous response is resolved only by
   the original typed selector, with bounded request duration and persistent
   capped backoff. The probe counter saturates but reads continue after a long
   outage. The typed Woo receipt settles the catalog slot; it does not prove a
   notification. Downstream must verify actual broker and provider receipts,
   including the original message ID before editing it. No status authorizes
   another write of an uncertain attempt.

**Coverage and ordered continuation:** A single frame is still limited to
eight creations and to the existing encoded byte budget. For a larger
eligible input, the existing worker obtains both the exact current ordinary
receipt and the source-wide complete pricing revision receipt for its retained
raw input. It then reserves ordered, additive parts before sending. Each part
uses the corresponding cumulative raw source revision and waits for its own
native Woo marker. A distinct transport generation time and ID order the
parts; they do not change the stored observation, captured event or first-row
hash. The final full transport snapshot uses the original products, catalog
structure, quarantine and raw source revision. It advances the catalog slot
only after ordinary current and source-wide complete receipts agree on it.
When a write outcome is unknown, it continues reading the exact receipt and
never sends that write again; later snapshots remain in the existing latest
slot. Authenticated manual delivery cannot overtake the protected lane.

If the exact original row hash no longer matches, the raw prior receipt
cannot be proven, a required record cannot fit, or receiver state is
inconclusive, the active input reports or retains a hold instead of claiming
coverage. Check `source_delivery_outbox` in `/api/status`. Do not clear the
queue, enlarge just the producer's limit, or substitute a current row as the
original capture. Before production enrollment, coordinate an exact package,
the actual WordPress receiver and broker, and an authorized no-replay test.

In the protected native journal, new observations also retain a bounded private
copy of the exact canonical first row and its byte digest. This copy is local
evidence; it is not included in the original event, notification facts, witness
request or viewer. It must not be used to publish stale inventory or prices.
Older journals or rows over the private size bound have no such proof; the
current row must not be used to fill the gap. If a newer genuine observation
edits or deletes a Code before its first catalog anchor, ordered continuation
can replace the unattempted input with the newer one and hold the unresolved
Code as explicit quarantine. Unrelated rows progress on that protected plan
only after the existing paired current/full-receipt checks. Any untouched real
creation inside that plan still requires its own protected marker. Neither a
previously admitted/ambiguous native operation nor the edited first creation is
settled by the projection. Quarantine protects exact catalog membership; it is
not a blanket freeze on site-owned repricing for earlier receiver rows.
