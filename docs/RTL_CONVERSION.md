# RTL Conversion

Patris Export includes an experimental opt-in RTL conversion path for mixed
Persian/Latin text.

The default output remains unchanged. Enable this only when the consumer expects
logical RTL ordering instead of the legacy visual ordering from Patris81.

## Backend Conversion

Use the CLI flag:

```bash
patris-export convert kala.db --rtl -o exports
patris-export serve kala.db --rtl --addr 127.0.0.1:8080
```

Or use configuration/environment:

```json
{
  "database": {
    "rtl_conversion": true
  }
}
```

```bash
PATRIS_EXPORT_RTL=1 patris-export serve kala.db
```

## Web Display Direction

The web viewer also has a settings checkbox named "Display table text
right-to-left". This is display-only; it changes table text direction in the
browser without changing backend conversion output.

## Current Scope

This is intentionally conservative for now. It handles common mixed
Persian/Latin text such as:

| Visual input | RTL logical output |
| --- | --- |
| `LAN8720 ماژول شبکه` | `ماژول شبکه LAN8720` |

For raw Patris81 lines containing Persian glyphs, horizontal whitespace and
numbers, RTL mode restores the logical position of a number while retaining the
order of its digits. The raw relay examples now read ماژول رله 4 کانال and
ماژول رله 6 کانال. Raw export and RTL-disabled output are unchanged. Only the
two product-name byte fields and their expected strings are stored in the
regression fixture. Mixed-script input and more ambiguous punctuation stay on
the existing conversion path.
