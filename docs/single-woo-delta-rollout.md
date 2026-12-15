# Single-Woo sender mode (default: legacy)

Existing-SKU absolute stock and purchase cost only. No fallback snapshots,
creation, category or identity edits, checkout, or alternate receiver.

    send_updates:
      single_woo_delta: true
      single_woo_peer:
        apply: false
        source_id: exact-enrolled-source
        dataset: exact-enrolled-dataset
        receiver_url: https://example.invalid/wp-json/digitalogic/patris/product-sync

Illustrative placeholders only. Preserve existing source-secret environment
reference and canonical pricing owner. Do not copy keys into this config.
The peer must match that canonical HTTPS origin, exact source and dataset,
and answer the exact read-only capability under the scoped machine credential.

Activation requires official signed package/publisher checks, isolated paired
native tests, exact site+machine roles, and independently confirmed empty legacy
active/latest slots and current acknowledged parent. Unknown prior outcome is
a hard stop: do not replay, clear, remap or skip it. Capture-only staging with
apply:false does not switch Woo. Do not change compatibility modes with an
attempted operation awaiting exact receipt. Preserve both legacy and adjacent
single-woo-v1 journal files. Restore prior config only through coordinated
release and after verifying no unacknowledged effect. A valid capability is not
a Woo effect, and a queue acknowledgement is not proof of purchaseability.
