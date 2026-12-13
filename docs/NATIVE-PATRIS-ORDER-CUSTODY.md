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

This source change wires neither the production native reader nor an order
WebSocket capability. It does not deliver a frame, reserve an ordinal,
open a subscriber, enable product config, start a new worker, alter the
trial, send Telegram, or write a Woo association. A future guarded opt-in
must provide the complete native reader, site-owned same-book enrollment,
prepared receiver and existing cursor/ACK family. A V4 reader without
`native_orders` support cannot read a journal containing order custody;
do not roll back to one or drop the field after first durable use.
