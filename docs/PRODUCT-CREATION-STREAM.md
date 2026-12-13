# Direct product-creation WebSocket stream

The existing `GET /ws` route has two distinct uses. A normal viewer connection
receives the current dataset and differences for display. A successful
negotiation of the exact **`patris.lifecycle`** WebSocket subprotocol exposes
genuine first-capture entries from the V4 journal, in durable sequence order.
The opt-in edit-only extension below can add newly observed revisions of
those same products. Neither mode emits raw viewer rows or replays history.
This is not the outgoing WordPress command WebSocket.

The direct Office adapter can take custody and queue a first notification
before the corresponding product reaches WooCommerce. The ordinary catalog
outbox and WordPress's protected creation-link transport are unchanged.
An independent, original-event-bound Woo commit can then authorize an edit
to the existing Telegram message; it must not authorize a second send.
This project does not send Telegram messages or assert provider delivery.

For an already seeded `patris_inputs` epoch, the filesystem watcher can
seal the first source row and offer it even while website pricing lookup
is blocked. It uses only the locally read Patris rows and the exact durable
source-mode proof from the native catalog head; it does not use a stale
website projection as current. The first early capture durably retains that
qualification for recovery if an uncertain catalog write later invalidates
the current head. An unseeded journal or a known Go-priced input cannot use
this path. Normal catalog publication still requires fresh authoritative
pricing, and a later Woo marker must still match the exact original row hash.

## Enable intentionally

This feature defaults to **off**. Alongside the existing protected
[V4 creation-link enrollment](PRODUCT-CREATION-CAPTURE.md), add these members
of `send_updates` in the protected server configuration:

```json
{
  "lifecycle_stream": {
    "enabled": true,
    "consumer_id": "example-office-broker",
    "token_env": "PATRIS_LIFECYCLE_STREAM_TOKEN",
    "notify_telegram": false,
    "track_updates": false
  }
}
```

Set the named dedicated machine bearer in the protected launch environment
on the producer and its sole consumer. Use an independently generated
high-entropy value of at least 32 printable ASCII characters. Do not copy
catalog/source-write or owner-read credentials, a WordPress signing key,
an n8n broker credential or a provider token into this field. Do not put
the value in config JSON, query parameters, logs, or shell history. Configure
the consumer for the exact expected source ID, dataset and consumer ID.

Set `notify_telegram: true` only for an explicitly authorized Telegram
enrollment, **before the first capture and when the protected stream is
enabled**. This inserts exactly `"telegram"` in the immutable event's existing
`notify_channels` array. The default array is still empty: a valid stream
may serve evidence without requesting a notification. This flag grants no
provider or recipient identity and never bypasses the consumer's independently
approved destination/purpose or durable notification receipts.

Start with the exact enrolled full baseline and a **new** V4 creation
journal. Enabling this stream on an existing non-stream journal refuses
startup without rewriting it or replaying its entries. A configuration
change requires restart. A restart of the already enrolled stream must
use the same journal, consumer ID, V4 scope and channel grant. An existing
no-notification epoch cannot be upgraded in place and previous event bytes
cannot be granted retroactively. Preserve the journal and
its custody on rollback; older capture binaries do not understand the
extra stream state. For a no-notification epoch, if stream serving is
disabled on a compatible binary while V4 capture continues, ordinals are
still retained. Do not pause a Telegram-granted epoch by changing its source
policy: the same journal refuses startup under a different grant or without
its stream binding. Pause the subscriber at its managed boundary instead;
pending source evidence and confirmed receipts remain intact.

### Optional tracked product edits

Only an already Telegram-granted stream may opt into
`send_updates.lifecycle_stream.track_updates`. Leave it absent or false
until the same enrolled consumer has its exact edit-only intake and
same-message effect authority enabled. Do not change the source epoch,
consumer, original record, or any existing cursor during this rollout.
Restart the producer through its managed task with the same protected
configuration and journal. Older binaries cannot reopen the new tracking
fields after tracking first persists state; pause the compatible
implementation rather than reverting a live journal to a pre-upgrade copy.

Startup and overflow recovery silently establish the latest trusted Patris
observation for each captured product. They do not manufacture a revision
from differences accumulated while tracking was disabled. A later
filesystem observation may offer verified title/unit/weight/category/serial
changes on the same global cursor even when Woo pricing is unavailable.
The original creation, callback/message reference and source bytes never
change. Stock-only changes to an otherwise unmodified visible projection
can advance the raw lineage with no edit. Stock, prices, costs and inferred
Woo availability never enter this update frame. Before external delivery,
only an unreserved candidate per product may coalesce; any reserved frame
is immutable and only exact custody can advance its cursor.

The compatible authenticated consumer sends
`X-Patris-Track-Updates: 1` on its existing WebSocket upgrade. This header
does not grant authority: it cannot replace the dedicated bearer and
enrolled consumer scope. A creation-only connection does not receive or
advance a reserved update; reconnect the compatible owner with its
unchanged durable ledger. The existing `subscribe`, `hello`, receipt-only
reconnect and ACK shapes are unchanged. The source outbox health projection
reports whether the tracked observer is enabled and its floor/deferred
counts, never the product data itself.

### Optional stock-below-reorder events

`send_updates.lifecycle_stream.track_stock_reorder` is default-off.
The existing enrolled Patris filesystem observer compares only exact
numeric raw `ALLANBAR` and `Sefaresh`, confirmed against the same eligible
Patris input row. Missing, invalid, duplicate, excluded/quarantined or
structural rows do not supply a comparison. The first valid observation
and known startup or overflow samples seed a quiet floor. Afterward,
only an observed `previous.total_stock >= previous.minimum_stock` to
`current.total_stock < current.minimum_stock` emits an episode, including
a change solely to the reorder point. Equality is outside the state.
A still-low row is not a new event; an observed exit and re-entry makes
another event. A gap does not become an inferred exit or crossing.

The observer persists the transition in the existing protected V4 journal
before waiting for remote catalog pricing or Woo. It uses no polling
sender, other receiver, recipient, or notification token. The existing
authenticated subscriber must explicitly send one
`X-Patris-Track-Reorder: 1` on its normal WebSocket upgrade to receive
the additional frame. An unsupported subscriber assigns no reorder
cursor. A reserved cursor must always be reconciled by the same
qualified subscriber; it cannot be skipped by downgrading the receiver.

The stream envelope remains `patris.product-creation-stream.v1`;
the exact keys of the new frame are `schema,type,cursor,original`,
with `type: stock_below_reorder` and the existing decimal-string cursor.
The exact `original` envelope still uses
`digitalogic.lifecycle.admission.v1` with `event_id,event_sha256,event_base64`.
Decode the bounded raw body as `patris.stock-below-reorder.v1`: source ID,
dataset, exact Code, optional plain product name, UTC observation time,
capture snapshot/source revision, canonical record hash and two exact
numeric pairs. The event ID is bare SHA-256 of
`"patris.stock-below-reorder.v1" + NUL + exact decoded body bytes`; the
event SHA-256 hashes only those raw bytes. Do not recode to compute either.
The existing `receipt_required` / exact native absence / `resume` /
durable `ack` protocol is unchanged, and the ACK confers custody only.
The receiver must separately deduplicate its approved Telegram and OSD
effects and retain their actual receipts. An unknown send is not replay
authority. Grafana should monitor current qualified state separately from
edge alerts; an already-low item on the first observation is not an alert.

The unassigned backlog is bounded to 4,096 episodes. An observer failure
is exposed in the aggregate health output and never overrides a protected
catalog or existing creation/update send. Recovery must preserve existing
episode bytes and pending receipts; do not reset or use an old binary on
a journal that already contains this capability's data.

### Optional evidence for a later applied Woo revision

`send_updates.lifecycle_stream.track_woo_evidence` defaults to false. It
requires tracked updates and the already scoped Patris-to-Woo source
credential (at least 32 bytes). This is separate from edit-only notification
admission. It does not by itself send an attestation or change the tracked or
catalog wire body.

For an ordinary catalog dispatch, the outbox pins the current local tracked
capture and explicitly transmitted row, independent catalog revision, exact
event/generation time, and SHA-256 of the existing bytes. It recognizes
acknowledged, reserved and queued/coalesced captures without assigning new
IDs. For a delta, its full snapshot proves the exact transmitted row
projection, but an omitted or quarantined row cannot prove delivery. The
record hash must match exactly. A later receipt can finalize a binding only
when the protected native read reports the same current event ID, raw input
revision and generation time with `applied` and zero pending/deferred rows.
After an ordinary complete response, one optional bounded status read is
shared across all bound rows in that event; it never retries a write. No
confirmed mapping is emitted if that read is absent or inconclusive. The
protected first-creation envelope and its separate continuation protocol
are deliberately unchanged.

The read-only internal handoff requires the acknowledged tracked head and
the current native catalog head to still match. The signed, base64-encoded
payload schema is `patris.tracked-woo-crosswalk.v1`; its wrapper uses
`patris.tracked-woo-crosswalk-admission.v1` and a lowercase hex
HMAC-SHA256. The MAC input is the wrapper schema, one NUL byte, then the
exact decoded payload bytes. The secret stays in the existing scoped
Patris/WordPress sites; neither n8n nor Telegram receives it. This is a
source-side attestation, not authority to mark Woo ready. The WordPress
owner must authenticate it and independently reread the current native
receipt, exact raw row and Woo ownership/projection under its delivery lock.
The n8n owner separately rejects stale effects and requires a previously
proved message reference.

`send_updates.lifecycle_stream.stage_tracked_woo` separately opts in to
the WordPress handoff; it defaults to false and requires `track_woo_evidence`
and the existing protected, same-origin pricing command WSS. After ordinary
catalog work, the same outbox worker stages only a current, tracked-ACKed,
native-applied proof. It freezes the compact sealed JSON (no added newline)
and one candidate identity in its existing durable creation journal before
issuing `digitalogic_stage_patris_tracked_woo` with that exact string as
`data.json`. A successful `queued` or `duplicate` receipt proves custody
only. If the command result cannot be established, including across restart,
it only calls `digitalogic_get_patris_tracked_woo_status` with the exact
candidate, update and catalog IDs and sealed-byte SHA-256; it never
automatically stages that update again, even after an exact `not_found`.
There is no REST fallback, new subscriber, or Telegram action in this
handoff. WordPress continues to independently verify Woo and own its
notification dispatcher.

Use WSS with normal certificate and peer verification, or use the loopback
socket through an existing authenticated encrypted tunnel/relay that connects
from loopback. A plaintext direct LAN connection and spoofed forwarding
headers are not accepted. Do not publish a raw viewer socket as a machine
feed or use a DHCP lease as permanent server identity. Verify the stream
capability on the intended running binary and require the selected subprotocol
before consuming data: an older build can ignore an unknown protocol.

### Optional managed Windows reverse SSH

The existing Windows scheduled-task launcher can own one optional loopback
reverse SSH child. With no `patris-reverse-ssh.json` next to the executable,
no tunnel is launched. The operator-only profile uses this shape:

```json
{
  "schema": "patris.loopback-reverse-ssh/v1",
  "enabled": false,
  "machine": "EXAMPLE-WORKSTATION",
  "host": "relay.example.org",
  "user": "example-user",
  "ssh_port": 22,
  "remote_port": 18443,
  "local_port": 18080,
  "ssh_executable_sha256": "<approved System32 OpenSSH executable SHA-256>"
}
```

Keep the profile disabled until the machine, approved SSH executable,
existing `id_rsa`, saved host key and remote loopback port are verified.
`Run-PatrisExportScheduledTask.ps1 -InspectReverseSshTunnel` with the usual
executable and DB path arguments validates the profile and reports the
selected peer/forward without opening the database or starting a child.
Add `-InspectReverseSshProfilePath` to validate a proposed profile outside
the staging directory without modifying the checked package.
The task runs SSH without reading implicit per-host forwards or inheriting
the application credential environment. Its one explicit reverse forward
binds both sides to `127.0.0.1`; configure the existing remote sshd not to
override this bind. Verify the actual sshd listener and its backend separately.

The SSH child starts only after the recorded Patris process owns the local
listener. A Windows Job Object owns the SSH child from process creation, so
normal task stop and abrupt launcher exit both reap it. A dropped connection
can restart the owned SSH child with bounded backoff without restarting
Patris. Do not adopt or kill an unowned SSH process: the managed restarter
holds if the matching forward survives shutdown. Keep the prior file and
task preimages, and use the owning task's guarded Stop and Start when changing
or rolling back the profile. A running SSH PID is not proof of remote
forward acceptance or receipt custody.

On Windows, the existing task installer also accepts
`-ImportProtectedEnvironmentVariable` for explicitly named machine
credentials. Under the task user's local application data, provision
`AtomicDeploy\PatrisExport\protected-environment\<name>.dpapi` as raw
CurrentUser DPAPI bytes. Both the directory and file must be owned by the
task user, have protected ACLs limited to that user and SYSTEM, and not be
reparse points. Only the name is present in the task action; this option does
not use the User or Machine environment registry as a fallback. Protected
and ordinary name lists cannot overlap. The value is decrypted only in the
Patris launcher process and is not inherited by the SSH child.

## Wire contract

Client offers `Sec-WebSocket-Protocol: patris.lifecycle` and sends
`Authorization: Bearer <dedicated token>` in the HTTP upgrade. The URL must
not have a query string, and browser Origin is not accepted. Before a silent
baseline/qualified config, production returns HTTP 503; an incompatible
transport is 403, missing or invalid bearer is 401, and a second subscriber is
409. These failures never fall back to the viewer. Selected subprotocol must
be `patris.lifecycle` on HTTP 101. Discovery through `GET /api/app` is a
boolean capability hint, not authentication.

All application messages are UTF-8 JSON text objects with
`schema: "patris.product-creation-stream.v1"`. Cursor fields are decimal
strings and are server-owned. The client must first send a `subscribe` with
exactly `schema`, `type`, `consumer_id`, `source_id`, and `dataset`.
The server validates the three scope values before offering a result.

| Type | Direction | Other fields / meaning |
|---|---|---|
| `hello` | Server | `consumer_id`, `source_id`, `dataset`, `cursor` (last durable ACK, or `"0"`), optional `last_receipt` (the stored ACK object). Does not contain a snapshot. |
| `creation` | Server | `cursor`; `original` with the exact four existing admission keys (`schema`, `event_id`, `event_sha256`, `event_base64`); `capture` with `snapshot_id`, `source_revision`, `generated_at`; `record_hash`; `product` with the captured optional `title`, `unit`, and `weight`, plus the private fields described below when granted. The source and exact Product Code remain in the original event, with leading zeros unchanged. |
| `update` | Server | Same cursor and exact original wrapper, with typed inner schema `patris.product-updated.edit-only.v1`, immutable `parent_creation`, prior source revision/row hash, current capture and approved `product` facts. The consumer must only edit a message already proven on that original route; this frame cannot authorize a send. |
| `receipt_required` | Server | `cursor`, `event_id`, `event_sha256`, `frame_sha256`. For an unresolved original offer after reconnect, never includes the original bytes. |
| `ack` | Client | Exactly `schema`, `type`, `cursor`, `event_id`, `event_sha256`, `frame_sha256`, and `admission_state: "committed"`. An ACK must come from the enrolled consumer's committed intake record, not from socket receipt, RAM, or a provider fallback. |
| `resume` | Client | Only in response to `receipt_required`: same exact seven keys as ACK, with `type: "resume"` and `admission_state: "absent"`. The enrolled broker must prove exact absence in its authoritative intake with no in-flight commit. The server may return the same hash-matching bytes once per connection, for this cursor only, without modifying its reservation. |
| `acknowledged` | Server | `cursor`, `frame_sha256`. Confirms the producer persisted the ACK. If this response is lost, the next `hello` reports durable progress. |

`event_sha256` hashes the decoded original bytes; `frame_sha256` hashes the
exact received `creation` text bytes (before JSON parsing or re-encoding).
Both are bare lowercase SHA-256 hex. The catalog capture digests keep their
existing `sha256:` prefix. Limit incoming control messages to 4 KiB and
outgoing creation frames to 32 KiB. Respond to normal WebSocket ping frames.
The first-frame timeout is 5 seconds; an idle subscriber must stay connected
to receive future observations. A malformed or mismatched command closes
the socket, not the viewer or catalog service.

With the explicit Telegram grant, new first observations may also carry
`product.category_code` (up to 128 Unicode code points),
`product.category_name` (up to 256, only alongside its exact code and from a
unique hash-verified category in that same capture), and `product.serial`
(up to 128, the recorded Patris serial, not a model or SKU). Missing, invalid
or placeholder values are omitted. These are private stream facts: they do
not widen the WordPress witness or include warehouse, stock or price inputs.
They are sealed in the same journal write as the original capture. Existing
captures are never enriched later, and existing offered frame bytes and
receipts stay unchanged. After the first enriched capture, keep a reader
that supports the optional journal fields for recovery; do not make an older
binary accept the journal by stripping evidence or clearing its cursor.

## Delivery and recovery

- The initial watcher baseline only seeds existing identities. A subsequent
  genuine observation atomically retains exact event bytes, first facts, and
  an ordinal; codes discovered in the same observation are ordered bytewise.
  Update, delete, reappear, manual refresh and old protected rows do not gain
  new ordinals. Later catalog coalescing cannot replace a captured event.
- One offer is persisted before I/O. The consumer must deduplicate via its
  existing durable intake on exact origin, event ID, original-byte hash and
  frame hash; return an ACK only when that record commits. Provider execution
  and evidence belong to the existing separate effect receipt.
- A reconnect or producer restart first gets a receipt selector only.
  Look up the exact original ID/hash and frame hash in the broker's
  authenticated, serialized intake. If committed, ACK without rereading
  the frame. Only positive exact absence, with no pending admission, allows
  the bounded read of the never-acquired bytes; this covers a crash after
  reservation but before the consumer could receive the frame. A generic
  HTTP error, lost response or provider timeout cannot show absence. Unknown
  stays held; do not skip a cursor, resend a provider effect, or clear
  the consumer state or producer journal as recovery.
- A release is accepted only after the actual source, private subscriber
  and existing notification path prove one genuine future event causes one
  send and, after authoritative Woo commit, one edit to the same bot/chat/
  message ID. A socket ACK alone proves neither effect.

## Diagnosing a disconnect

The existing status response may include
`source_delivery_outbox.lifecycle_stream_recent_closes`: at most eight
process-local records for authenticated stream attempts. These contain UTC
timestamps, fixed phase and error classes, actual received close codes when
available, and timestamps for received and locally written Ping/Pong frames.
A completed Pong or Close write does not prove receipt by the subscriber;
match it with the subscriber's evidence for the same interval. A missing
close code means no code was observed in that direction, not that the peer
sent code 1006. History empties on a producer restart. It contains no peer
reason text, addresses, identifiers, frames, or credentials and does not
change the durable cursor or delivery behavior.
