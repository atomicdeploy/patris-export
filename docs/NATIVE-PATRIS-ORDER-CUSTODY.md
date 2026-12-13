# Native Patris order custody (source seam, default inactive)

This seam deliberately separates three decisions:

1. Qualify a native finalized Patris order in an explicitly enrolled fiscal
   book and durably retain one immutable `patris.order.created` capture.
2. Independently bind the exact Zan PDF bytes and artifact revision to that
   capture. A preinvoice, old reprint, an OCR guess, or filename alone does not
   prove the binding. PDF failure must not rewrite a genuine order capture.
3. Separately prove an explicitly referenced Woo order and exact line,
   variation and quantity equality before the existing Woo owner can link
   it. WordPress delivery and Telegram cannot authorize native capture.

`recordNativePatrisOrders` is an internal source-only boundary in the existing
`sourceDeliveryOutbox` and uses its mutex and the existing V4 journal atomic
persistence. A protected caller must supply a coherent complete snapshot for
the pre-approved book and fiscal identity, a monotonic native record
high-water mark, and the original source document lineage. A native record
does not authenticate itself via JSON or a printed label. A missing,
partial, different-book, conflicting, or regressed snapshot fails closed.

A deliberate first baseline stores existing active and retired identities
silently. It does not allocate a stream cursor. The only captureable candidate
here is an independently qualified active finalized Noe 1 document whose
native rows all follow the prior watermark and whose first issuance is
unambiguous. Noe 19 preinvoices are excluded, previously seen documents never
remint, and new-to-this-observer correction or historic rows are marked
without a creation. This current conservative boundary is limited to the
qualified source shape; different native types and calendar or rollover
semantics need their own proof. Opening or reinstalling the service does not
reset the baseline. Event identity is stable across revisions, separate
from the exact captured event JSON and hash. The capture clock means
observation time, not an inferred native issue timestamp.

The existing OS watcher can register the `wraz.db` sibling of the currently
selected local `kala.db`. It never discovers or scans other books. This
provider has no effect unless the protected lifecycle config explicitly sets
both `native_order_book_sha256` and `native_order_fiscal_year`. The book
digest is SHA-256 over `patris-native-order-book\0` followed by the lowercase
canonical absolute book directory with forward slashes. The fiscal year
must be the qualified four-digit native Jalali year. Registration and
reading an enabled but temporarily failing order source never take the
product watcher down; those failures surface in the existing bounded
`native_order_capture` status. The native reader uses a bounded existing
coherent local copy. Wraz fields are allowlisted; unsupported document types
do not enter this source, and definite invalid candidate groups are held.
The catalog-only config has no default order source.

Local capture does not allocate a stream cursor. The existing authenticated
WebSocket may offer the closed `order_created` frame only when the protected
`stream_native_orders` setting and exactly one
`X-Patris-Track-Orders: 1` header are present, and the original local book
and fiscal scope match. Both are off by default. This is a receiver-first
operation: the existing broker must durably admit the opaque native event
and return the exact receipt without waiting for PDF, a recipient grant,
Woo or a provider. No new subscriber, worker, destination or effect is
created, and previously silent baseline identities are never offered.

An offer reserves one ordinal in the existing mixed stream and freezes the
exact outer bytes before any write. The authenticated peer reconciles a
lost acknowledgement via the existing `receipt_required` and exact ACK or
serialized absence. A pending order reservation always remains readable
for matching ACK, even after turning off new order offers; an absent result
cannot re-offer with the capability or producer setting off. Before disabling
either endpoint operationally, drain and prove the existing cursor is
settled. Never skip an ordinal, clear a reservation, or regenerate an already
offered event. Separate PDF association and any staff delivery remain out
of scope for this transport.

A V4 reader without `native_orders` support cannot read a journal
containing order custody. Likewise, after the first transport reservation,
use a compatible reader that preserves `native_order_stream`. To stop new
offers, disable only `stream_native_orders`; to stop local observation,
remove both local enrollment fields as well, retaining the current journal
and all post-cut product records. Do not start an old binary or restore a
stale journal.

## Independent Zan PDF readiness

The same native `FileWatcher` can optionally watch one protected, absolute,
non-recursive folder for PDFs. Set both `native_invoice_pdf_directory`
and `native_invoice_pdf_scope_sha256`; the latter hashes
`patris-zan-pdf-folder\0` followed by the lowercase canonical local folder
with forward slashes. Both are off by default. A missing or unreadable
folder/spool reports scoped status and does not stop the catalog watcher.

The initial stable folder baseline is silent. New names first observed
after that floor qualify only on an exclusive-with-respect-to-writers
stable read on Windows, a closed PDF container, a new exact content hash,
and protected storage. Renamed copies, prior names, old timestamps and
already-known digests do not produce a new event. Uncertain active writers
are retried by the existing watcher, not a second scheduled scanner. The
Windows reader can hash a stable hard-linked file to suppress historical
or linked copies without treating those links as ready artifacts. A new
artifact and the protected stored copy require unambiguous single-link
custody. One archived alias does not hold up the whole folder baseline. The
Windows spool inherits only the actual producer SID and SYSTEM from a
protected ACL. Source data is not overwritten or printed.

`patris.invoice.pdf.ready` seals source, folder-scope digest, exact PDF
SHA-256, byte length, immutable event ID and UTC observation time. No
filename, path, customer, order identity, financial data, PDF bytes or
destination is published by this signal. The PDF bytes remain local in the
protected content-addressed spool and are rehashed after placement. The
V4 capture member records evidence only after that proof. No transport
is enabled by local readiness alone.

The existing WebSocket can offer `invoice_pdf_ready` metadata only
when the protected `stream_native_invoice_pdfs` flag is enabled and its
already authenticated peer presents exactly one
`X-Patris-Track-Invoice-PDF: 1` value. The exact four-field carrier and
original seven-field raw event use the same mixed stream, scoped folder,
cursor and receipt rules as other native kinds. The existing broker role
independently pins the original locally enrolled scope and floor. The
receipt means durable metadata admission, not authority to fetch, disclose
or send a document. No side path, new subscriber, job or destination is
created.

The only outstanding offer is stored before network I/O; after reconnect,
reconcile the original exact ACK or authenticated serialized absence.
Drain before disabling either endpoint. A known committed receipt can
settle after prospective disable, but the disabled sender will not resume
an absent offer or skip its cursor. Keep compatible V4 custody for
`native_invoice_pdf_stream` after the first offer; do not restore an older
journal. Never treat this event as proof of invoice identity, current
native revision, official artifact, n8n execution or recipient delivery.
