# Established Patris SKU lane: non-release candidate
Stand-alone price-input lane is separate from the protected creation/outbox,
which remains responsible for complete native catalog delivery. It is not
enabled until an authenticated receiver baseline/enrollment and transport are
installed and the receiver fences every ordinary writer. This checkout does
not install a live route, credentials, config, or services.

* Only genuine observed PatrisInputs snapshots may propose known enrolled
  SKU facts; no catalog, stock, create, or public pricing command is sent by
  this prototype. Keep one unresolved effect per SKU and coalesce later facts.
* Scoped metadata is validated against an enrolled Woo/owner generation and
  exact prior effective receiver hash. A body ID is bound to the exact scoped
  price inputs and per-SKU sequence. Commit intent before offering; restart
  proceeds with exact status only. No fallback to generic receipt.
* Local watcher hook and distinct scheduling are conditional on the explicit
  qualified lane. Transport must use a pinned, purpose-bound grant; a boolean
  in unchecked remote JSON is not a trusted attestation. Test mock is not an
  installable protected transport. Exact paired endpoint and real receiver
  cross-lane transaction proof remain required.
* An unresolved protected catalog operation remains separate. This lane cannot clear it.
  Existing full snapshots are fenced **on the receiver**; the sender still
  preserves original full bytes and doesn't rewrite legacy ordering.
* Timeline is a separate bounded 32-event, additive sibling. UTC boundaries
  and elapsed monotonic time are recorded separately for protected offer and
  protected receipt only. Missing timestamps/history stay missing; durable
  queue age is not a duration. Watch observation is not a transaction-level
  authored timestamp; durable file write remains an incident proxy only.
* Staged tests use synthetic product records. No end-to-end SLA before paired owner activation.

## Paired HTTPS adapter (dormant)
The optional startup loader is wired to the native watcher and uses the
already enrolled HTTPS origin and machine source/owner credentials (the same
X-Patris-Product-Sync-Secret + bearer dual-bound mechanism). No credentials are
logged; proxies and redirects are disabled. It has no legacy fallback for
unknown offer results. With PATRIS_ESTABLISHED_PRICE_ENROLLMENT and
PATRIS_ESTABLISHED_PRICE_OWNER_PUBLIC_KEY absent, it makes no fast-lane request
and does not create its state file.

Activation requires an independently verified owner signer key (raw Ed25519
public key, base64url without padding), an absolute ACL-protected enrollment
file, exact configured destination digest/origin, source/dataset, bounded
epoch/expiry and exact Woo ID/baseline per SKU. Signable bytes are purpose +
NUL + body, carried as strict payload_base64 and signature_base64 fields.
Sender posts the sealed selector to /wp-json/digitalogic/v1/product-sync/
established-update and the same selector to its /status subpath for a
read-only check. Receipt verification is domain-separated; it binds
request/SKU/sequence/Woo ID/generation and requires owner input and effect
digests. The receiver signer and enrollment interface are prerequisites, not
provisioned. Existing dual request authentication alone does not provide
that response attestation.

Rollout order: land receiver transaction, ordinary snapshot fences and signer
first with activation off. Verify late older same-SKU normal snapshots cannot
overwrite newer owner state. Test independently with actual paired backend.
Install package with enrollment absent, verify ordinary health/rollback hashes,
then enable only an authenticated small allowance under current owner currency
approval. To roll back, remove all dedicated opt-in settings and restore the prior
signed package, keeping existing outbox+diagnostic+lane files intact. If any
new effect is reserved, use exact scoped receiver receipt or preserve it as
unknown; do not strip/repair persisted state manually. Earlier protected catalog operations stay untouched.

## Exact signed ordinary successor and queue aggregate
The sender also requires an independently provisioned source Ed25519 signer
in the protected absolute file named by PATRIS_ESTABLISHED_PRICE_SOURCE_SIGNER_FILE.
Contents: raw URL-safe base64 of the 32-byte dedicated seed, no padding. Its
public key must differ from the owner response signer and must be pinned by
the receiving service. A missing, wrong or unpaired key disables activation.
Private tests synthesize the whole authority, never use production keys.

Before an overlapping equivalent ordinary offer, the new sidecar stages and
fsyncs its own per-SKU source-signed intent. It binds exact ordinary event and
source revision, verified prior fast request ID and sequence, owner generation
and SKU. The sender does not include prices, a full catalog, timestamps as
rebase authorization, or an invented Woo projection hash. Positive independently
signed admission for the identical tuple permits the original normal offer;
admitted is not rebased. After any uncertain intent POST, restart reads its
exact status only. Receiver's independent, correctly signed rebased result is
required for final success and must carry authoritative projected record hash;
an old carrier cannot reuse a different event's admission. Prior protected catalog operations cannot be cleared retroactively. Unverified cases fail closed.

The same-locked source_delivery_outbox.queue_snapshot exposes only verified
aggregate legacy slots depth, sampled_at, and oldest_enqueued_at. Missing/
invalid or failed durable writes emit read_ok=false and omit depth/age. This is
not an invoice queue, PHP worker metric, or native transaction completion.
