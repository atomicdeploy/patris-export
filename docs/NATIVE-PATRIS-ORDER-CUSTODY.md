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

No order WebSocket capability is wired by this change. It does not deliver
a frame, reserve an ordinal, open a subscriber, start a new worker, alter
the trial, send Telegram or write a Woo association. A later matched
receiver must admit and ACK exact order evidence independent of attachment
availability before the same cursor can carry orders. A V4 reader without
`native_orders` support cannot read a journal containing order custody.
For recovery after enrollment, use the same compatible reader with the two
enrollment fields omitted, retaining the current journal and all post-cut
product records. Do not start an old binary or restore a stale journal.
