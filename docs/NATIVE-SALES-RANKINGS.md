# Patris native sales rankings (read-only)

The existing `/api/recent-sales` contract is deliberately not changed: it
accepts externally qualified positive events and bounded windows, and does
not cover native sale returns or all history. This callable companion uses
the same existing maintained Patris converter in read-only temporary-copy
mode. It does not open a server, change the existing product watcher,
touch the delivery outbox, create an event, print a document, or publish a
price. The primary Windows source is explicitly enrolled as
`C:/Patris/data4/wraz.db`; no automatic book discovery or multi-book
merging. The previously verified other books have overlapping business
dates and non-equivalent overlapping Recno values, not an approved shared
identity. The "all" result is partial to the verified active source.

## Accounting and time contract

The native installed Patris English transaction list in `lang2.txt` has the
empty type zero at line 217, Sale at 218 (Noe 1), Purchase at 219 (Noe 2),
Receive Cash at 220 (Noe 3), Sale Return at 231 (Noe 14), Purchase Return at
232 (Noe 15), Receive to POS at 234 (Noe 17), and Order at 236 (Noe 19).
The reader checks the actual resource before every live read. Prior native
printed-document reconciliation independently established that `Total` is
the product quantity, and the previous corrected invoice proof established
that negative Noe is a retired revision; this is not a negative quantity
entry that should be subtracted a second time.

- Include active Noe 1 signed line quantities; subtract active Noe 14
  positive return quantities on their recorded business dates. Reject or
  hold other types, pre-invoices, deleted versions and invalid identities.
- Group by native fiscal year, formal document ID and transaction kind;
  preserve every unique native Recno line. A complete active revision
  supersedes earlier retired rows. A simultaneous active identity conflict
  or a retirement at/after an active row is held; affected periods are
  partial. Historical retired-only groups are not sales. Private account
  identifiers are used only inside the process to detect conflicts, not
  emitted or persisted. Product Code is an exact decimal string; textual
  leading zeros are preserved.
- Sum signed quantities with exact scaled decimal arithmetic and include
  only positive net quantities. Rank descending; tie-break by exact
  byte-lexical Product Code. Keep up to 48 ordered items.
- Timezone Asia/Tehran: day at local midnight, week at Saturday midnight,
  month/year at the first day of the current Persian month/year. Native
  dates are date-only; all rows in the current day saved by the coherent
  source observation are eligible. `to` is the exclusive observation time
  in UTC, not an inferred per-invoice timestamp. For partial historical
  coverage from is the first actual available date. No rank or count is
  fabricated on invalid global source.

## Output (safe for the authorized consumer)

`patris.sales-rankings.v1`: closed envelope
`{schema,generated_at,source_revision,timezone,periods}`; periods exactly
`day,week,month,year,all`, each `{status,from,to,items}`. Date fields are
UTC ISO 8601 with Z (`from` null only when no trustworthy range is
available). `status` is ready, partial, or unavailable. Each item contains
only `{product_code,rank}` with consecutive positive ranks. There is no
raw quantity, amount, document ID, person, customer identifier, timestamp
of individual activity or source path in this envelope. An empty ready
period means no eligible positive net rows in that period at the
observation, not a missing or failed feed. A consumer must not replace a
previous ready feed with an unvalidated or malformed read.

## Live invocation

Use the existing pinned Windows converter (same maintained read-only
mechanism used for native invoice verification) and the existing synthetic
configuration so no application credentials, sends or live config are
opened. Exact current owner invocation from this worktree:

```powershell
node scripts/reporting/native-sales-rankings.cjs `
  --reader '<existing qualified Patris Export executable>' `
  --reader-sha256 '<exact reader SHA-256>' `
  --config 'testdata/recent-sales-config.synthetic.json' `
  --source 'C:/Patris/data4/wraz.db' `
  --language 'C:/Patris/lang2.txt'
```

Invoke once per authorized refresh. Stdout is exclusively the compact
safe envelope; error stdout is empty and exit nonzero. The caller must
validate the result, then publish by a same-directory atomic replacement
at its existing protected Office receiver path. It must not publish
partial bytes, treat an unavailable run as all zeros, give a public
consumer raw commercial amounts, use a second writer, or restart the
protected catalog task. The source command does not create its own
scheduler or provider action. Its actual source revision hashes one
coherent local Wraz content identity and the rank contract scope.

Run the focused invariant tests directly:
`node --test scripts/reporting/native-sales-rankings.test.cjs`.

## Dedicated publisher dispatcher

The separately approved Office receiver command is the fixed
`/usr/bin/php /opt/digitalogic/home-rankings/ops/home-rankings/receive-sales.php`
on the existing `root@office.digitalogic.ir` SSH profile, without overriding
its configured port. The other Office hostname is not the WordPress host
and does not carry this receiver. The
dispatcher has no configurable remote host, command, filename, or shell
interpolation. Before reading any source data it verifies the effective
SSH host/user/port (`office.digitalogic.ir`, `root`, 22), then checks the
receiver's installed SHA-256 and exact owner/group/mode of the receiver and
the protected destination directory with a fixed, input-free remote read.
Successful SSH authentication alone is never permission to send; absent,
different or inaccessible receiver identity blocks the source read and
transfer. It does not open a second source, legacy Commerce Mesh,
public HTTP API or receipt-replay queue. It receives native rank-only data
in process, checks the entire closed payload and actual UTC clock, and
sends the one compact LF-terminated JSON byte sequence only on SSH stdin.
It refuses stale, future, malformed or unavailable snapshots before a
network call; partial and genuine empty ready periods remain valid.

The signed-off receiver stdout contract is one JSON line with LF and
exactly: `state` (must be published), `generated_at` (exact input string),
`sha256` (lowercase bare 64-hex digest of canonical bytes persisted by
Office), and `stdin_sha256` (lowercase bare 64-hex digest of the entire
actual input including LF). Receiver canonical bytes may differ from
input, so the sender checks the shape of the persisted digest and
compares the independently returned stdin digest with the exact bytes
sent. Any nonzero exit, timeout, malformed/duplicate field, wrong digest,
wrong clock or unknown transport is an unconfirmed outcome, not a
success or resend instruction. There is no automatic same-frame retry.
Only the next cadence's fresh native read can generate a different
observation. No untrusted receipt reason, rank payload, raw source,
secret or SSH output is logged by the dispatcher.

The callable is `native-sales-rankings-dispatcher.cjs`, requires explicit
`--execute` followed by the same five arguments as the read-only ranker,
and must run under the existing interactive Windows owner after receiver
readiness and an explicit production publication window. It reserves no
new role or key. Effective profile check 5 s, receiver check 12 s, native
read 60 s, transfer 25 s and whole dispatcher budget 115 s. There is only
one data-bearing SSH call per cycle, no parallel cycle. Native SSH uses the
existing user identity and known-host handling, noninteractive with no
PTY. The owner must first create and restrict the fixed local directory
`%LOCALAPPDATA%/AtomicDeploy/PatrisExport/home-rankings`; the dispatcher
will not create it. Its exclusive create-new `dispatch.lock` is held for
the whole single attempt. An abandoned or foreign lock is not repaired
automatically; the same owner must first verify no owning process or
publisher remains before removing the exact stale reservation. The
dispatcher stores no prior payload or replay instruction. Normal path
removes only its own marker. After a validated successful receipt it
atomically retains the same four safe fields in the protected
`last-published.json` (file flush then same-directory rename), refusing
an older/equal local timestamp or malformed previous receipt. A private,
atomically retained `last-attempt.json` records only the stage, UTC clock,
elapsed time and bounded error code, not source data or SSH output. A failure
does not replace the previous receipt. If retention itself fails after
Office may have committed, report the local confirmation failure and
never replay that frame. The subsequent independent cadence may make a
fresh source observation.

Existing minute-trigger tasks are unrelated OSD recovery supervisors;
the legacy commerce and sender-metric tasks are not suitable. A
separately approved dedicated producer suggestion is therefore the
disabled `Digitalogic-Patris-HomeSalesRankings` proposal generated by
`native-sales-rankings-task-plan.ps1`. It only emits a reviewable XML
and exact source pins to stdout, without task registration, enabling,
filesystem creation, source read or transport. It uses the actual
existing HeadlessPowerShell executable pinned by the owner, current
interactive Windows SID, LeastPrivilege, one PT1M indefinite repetition,
IgnoreNew, a 150 s native task execution limit (headroom beyond the internal
deadline so slow native startup does not cut an in-flight child), distinct task name,
StartWhenAvailable, and Enabled=false. The supplied source wrapper
`run-native-sales-rankings-dispatcher.ps1` checks the same SID and the
exact dispatcher, ranker and config SHA pins before launching the
explicit dispatcher. No previous Mesh or Patris task is changed. The
publisher and Windows owner must verify the exact receiver installation,
owner-protected local directory, task name absence, source pins and one
first real receipt before any later task registration/enabling. For a
previously registered disabled instance, the proposal requires the exact
exported native task XML SHA, matching interactive limited owner, and no
reservation lock; a mismatched or active preimage is refused. It never
modifies the task itself. If this
dedicated proposal is approved, rollback disables only that task, waits
for its own bounded child/receipt disposition, and removes only its own
exact task definition after ownership review; preserve other tasks and
last valid Office file. No rollback is performed or needed for source
preparation alone.

Run source-only tests (no SSH) with:

```powershell
node --test scripts/reporting/native-sales-rankings.test.cjs scripts/reporting/native-sales-rankings-dispatcher.test.cjs
```

The Windows native source test `test-native-sales-rankings-task-plan.ps1`
uses the owner-provided existing Node, HeadlessPowerShell, reader and
config pins. It parses an unregistered native COM task object and runs
only a temporary fake dispatcher through the pinned existing headless
runner; actual task registration and network transfer are excluded.
