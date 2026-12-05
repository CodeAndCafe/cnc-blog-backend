# Port map: cnc-blog-backend

1 of 9 units have a Rust port; no original changed since it was recorded.

## Ports

| Unit | Crate | In Rust | Kept in the original | Cases | Last diff | Original | Last change |
| --- | --- | --- | --- | ---: | ---: | --- | --- |
| `src/util/` | `rust/util-rs` | `formatSlug`, `validateEmail`, `validatePassword`, `validateConfirmPassword` | - | 230 | 230/230 | unchanged | 2026-12-02: lifted to pure Rust (1 unit), replay 57/57 |

## Whole app

| Glue | Runs |
| --- | --- |
| `rust/app/src/units/util.rs` | Rust only |

## Not ported yet

In the order `analyze` suggests.

| Unit | Status | Lines | Exports | Readiness |
| --- | --- | ---: | ---: | ---: |
| `src/app/middleware/` | ready | 61 | 0 | 93 |
| `src/routes/` | ready | 127 | 0 | 86 |
| `src/app/models/` | ready | 124 | 0 | 82 |
| `src/constant/` | ready | 8 | 0 | 98 |
| `src/config/db/` | caution | 12 | 1 | 92 |
| `src/app/controllers/` | ready | 354 | 0 | 68 |
| `src/server.js` | ready | 60 | 0 | 73 |
| `src/config/` | caution | 86 | 1 | 67 |

Regenerate with `rust-anything map "d:\NFCNCProjects\cnc-blog\cnc-blog-backend" --write`. Commit this file: when the original changes upstream, the next map marks every port whose recording it outdated.
