# App replay

Build: `D:/NFCNCProjects/cnc-blog/cnc-blog-backend/go/app/bin/server.exe`

Passed: 195/196

Fallback rate: not reported by this build

## Distinct differences

| Cases | Id | Where | Kind |
| ---: | --- | --- | --- |
| 1 | `6591b220` | `body $.message` | value |

## Failing cases

### 025-json-malformed-400

Arguments: `POST /api/Users/Login`

at body $.message, char 0: expected "⟨k⟩ey must be a str…", got "⟨i⟩nvalid character…"

body:

```diff
- {"status":400,"message":"key must be a string at line 1 column 2"}
+ {"status":400,"message":"invalid character 'b' looking for beginning of object key string"}
```
