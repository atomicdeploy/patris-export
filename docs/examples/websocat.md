# WebSocat Terminal Inspection

Use WebSocat to inspect Patris Export WebSocket messages directly from a terminal.

The WebSocket endpoint is:

```text
ws://127.0.0.1:8080/ws
```

If you run the local Windows helper, the port may be `18080`:

```text
ws://127.0.0.1:18080/ws
```

## Start The Server

```bash
patris-export serve kala.db --addr 127.0.0.1:8080 --debounce 500ms
```

## Inspect One Message

The first WebSocket message is the initial snapshot. Large databases can exceed
WebSocat's default buffer, so use a larger `-B` value.

This is the viewer stream, not a workflow queue. It sends `type: initial`
without a subscribe message. `initial.added` is the snapshot population, not
new products. A later `update.added` only means a row is new to the current
viewer diff baseline. Control messages and disconnects do not provide an
authoritative product event or replay cursor. Use this stream only within the
private viewer boundary; do not route its bulk payload to n8n or notifications.

In `/api/app`, `capabilities.websocket_viewer` describes this stream and
`capabilities.websocket_product_creation` is `false` until a protected
lifecycle binding is installed and silently seeded. While unavailable, a
handshake offering `patris.lifecycle` fails with HTTP `503` and JSON
`{"error":"product_creation_stream_unavailable"}`. It never falls back to
the viewer or sends a snapshot. Older builds may silently fall back; a missing
capability is not support. See [the protected machine stream](../PRODUCT-CREATION-STREAM.md)
for the separate authentication, frames, and receipt requirements.

PowerShell:

```powershell
websocat -1 -B 8388608 ws://127.0.0.1:8080/ws | python -m json.tool
```

Bash:

```bash
websocat -1 -B 8388608 ws://127.0.0.1:8080/ws | python3 -m json.tool
```

Expected top-level fields:

```json
{
  "type": "initial",
  "timestamp": "2026-07-10T07:57:52+03:30",
  "file_name": "kala.db",
  "file_path": "C:\\Patris\\data4\\kala.db",
  "total_count": 994,
  "added": []
}
```

## Watch Beautiful Summaries

PowerShell:

```powershell
.\scripts\windows\Watch-WebSocat.ps1 -Url ws://127.0.0.1:8080/ws
```

Bash:

```bash
./scripts/watch-websocket.sh ws://127.0.0.1:8080/ws
```

Example output:

```text
[2026-07-10T07:57:52+03:30] initial file=kala.db records=994 added=994 path=C:\Patris\data4\kala.db
[2026-07-10T07:58:12+03:30] update records=995 added=1 modified=0 deleted=0
[2026-07-10T07:58:14+03:30] process_info patris81=1 file_in_use=false
```

Use raw mode when you want the full JSON stream:

```powershell
.\scripts\windows\Watch-WebSocat.ps1 -Url ws://127.0.0.1:8080/ws -Raw
```

```bash
./scripts/watch-websocket.sh ws://127.0.0.1:8080/ws --raw
```

## Send A Toast Through The WebSocket

PowerShell helper:

```powershell
.\scripts\windows\Watch-WebSocat.ps1 `
  -Url ws://127.0.0.1:8080/ws `
  -ToastTitle "WebSocat check" `
  -ToastMessage "Terminal message path works"
```

Raw WebSocat:

```powershell
'{"type":"toast","title":"WebSocat check","message":"Terminal message path works","native":false,"broadcast":true}' |
  websocat -B 8388608 --max-messages=1 --max-messages-rev=2 ws://127.0.0.1:8080/ws
```

The first line is usually the initial snapshot. The second line should be the
broadcast toast message:

```json
{"type":"toast","title":"WebSocat check","message":"Terminal message path works","source":"websocket"}
```

Set `"native":true` to also try a native OS toast from the server process.

## Trigger An Immediate Refresh

Use this when you explicitly want to reload the local source immediately:

```powershell
'{"type":"refresh"}' |
  websocat -B 8388608 --max-messages=1 --max-messages-rev=2 ws://127.0.0.1:8080/ws
```

The server replies with the current update payload after it reloads the source.
This manual action is separate from deterministic operating-system source
events and is not a recurring reconciliation mechanism.

## Tips

- Use `-B 8388608` or larger for big databases.
- Use `-1` when you only want the first snapshot.
- Use `--max-messages=1 --max-messages-rev=2` when sending one stdin message and reading the initial response plus one reply.
- If your terminal cannot render Persian text, switch it to UTF-8 first.
