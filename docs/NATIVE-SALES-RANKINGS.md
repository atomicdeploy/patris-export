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
