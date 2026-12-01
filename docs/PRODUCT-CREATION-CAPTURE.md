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
3. Creation metadata is not coalesced with the active/latest catalog delivery
   slots. A failure writing the journal is surfaced, not silently skipped. A
   subsequent failure writing the catalog outbox does not duplicate a creation
   if the observation is retried.

The journal is the source outbox path with `.product-creations.json` appended.
Its snapshot of lifetimes and events is replaced atomically. Keep it private and
back it up with the existing outbox. Its namespace is bound to the exact source
ID and dataset; do not use it for another company or reset it to clear a pending
item. Older binaries ignore this companion file and can still open the existing
catalog outbox. A corrupt journal fails closed when capture is enabled. The
journal has a size bound and no automatic eviction; observe the bound before
qualifying a large dataset. If the source itself misses an intermediate product
before it reaches any complete watcher snapshot, capture cannot reconstruct it.

## Identity and acceptance

The journal stores `event_id`, `source_revision`, `snapshot_event_id`, and
`source_observed_at` against the exact Product Code in the source/dataset scope.
It does not copy names, prices, stock, categories as product events, or order
data. The ID is `sha256:` followed by the hex SHA-256 of Go's `encoding/json`
encoding of `['product.created', source_id, dataset, product_code]` as a JSON
string array. Revision and timestamp are evidence and do not change the ID;
Product Code is never converted to a number. The snapshot ID is evidence at
capture, not a promise that that exact coalescible snapshot reached the receiver.

The existing status response adds only `baseline_seeded` and `captured_count`
under `source_delivery_outbox.product_creation_capture` when enabled. Captured
does not mean a WooCommerce product was read back, queued to Codex, admitted by
the broker, or accepted by a notification provider. These are separate receipts.
Use the existing materializer and after-commit bridge for those downstream steps;
do not create a second WooCommerce product from this journal or publish a shell.

The authenticated broker handoff and consumer acknowledgement are separate work.
Reuse the ID rather than hashing a fresh ID from every delivery attempt. This
feature does not infer a Patris order/invoice or synthesize one from recent-sales
aggregates; these require their own authoritative source mapping.
