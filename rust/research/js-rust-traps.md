# JS-to-Rust Semantic Traps & Bridge Research (`cnc-blog-backend`)

Primary-source analysis of every high-severity migration risk flagged by `rust-anything analyze --json` in `d:\NFCNCProjects\cnc-blog\cnc-blog-backend`, plus `napi-rs` bridge pitfalls for the Wave 0 `start_here` unit (`src/util/`).

---

## 0. Verified Toolchain & `rust-anything analyze` Inventory

Measured directly against the workspace runtime and `node_modules/` on this host:

| Component | Verified Version / Value | Primary Source |
| :--- | :--- | :--- |
| Node.js / V8 / ICU / Unicode | `v24.20.0` / V8 `13.6.233.17-node.53` / ICU `78.3` / Unicode `17.0` / Node-API `10` | `node -e "console.log(process.versions)"` |
| Rust toolchain | `rustc 1.100.1 (20ddd0171 2026-11-25)` / `cargo 1.100.1` | `rustc --version` |
| Express | `5.1.0` (`query parser` default `'simple'` -> `querystring.parse`) | `node_modules/express/package.json:4`, `lib/application.js:97`, `lib/utils.js:160-171` |
| Mongoose | `8.15.2` (`Document.prototype.toObject` -> `this.$toObject(options)`) | `node_modules/mongoose/package.json:4`, `lib/document.js:4128-4130` |
| `mongoose-slug-generator` | `1.0.4` (delegates to `speakingurl`) | `package.json:25`, `node_modules/mongoose-slug-generator/lib/slug-generator.js:3,109-117` |
| `bcrypt` | `6.0.0` (native N-API addon) | `node_modules/bcrypt/package.json:14` |
| Test suite | `0` test files (`direct_tests: 0` across all 9 units) | `rust-anything analyze --json`, `package.json:9` |

### High-Severity Risk Inventory (`rust-anything analyze --json`)

| Unit (Wave) | Flagged Risk | Severity | Count | Primary Source Location(s) |
| :--- | :--- | :--- | :---: | :--- |
| `src/util/` (Wave 0, `start_here`, 4/4 bridgeable exports) | `regex-syntax` | `high` | 4 | `src/util/format.js:9`, `src/util/format.js:10`, `src/util/validate.js:2`, `src/util/validate.js:8` |
| `src/util/` (Wave 0, `start_here`) | `intl` | `high` | 1 | `src/util/format.js:2` (`.normalize("NFD")` on line 3) |
| `src/app/controllers/` (Wave 1) | `string-offsets` | `high` | 1 | `src/app/controllers/PostsController.js:18` (`posts.slice(startIndex, endIndex)`) |
| `src/config/` (Wave 1, `caution`) | `string-offsets` | `high` | 2 | `src/config/passport.js:44` (`.slice(-10)` and `.slice(-2)`) |

*(Also flagged at lower severity on `passport.js:44`: `number-semantics` x2 and `clock-and-random` x2.)*

---

## 1. `regex-syntax` (x4) & `intl` (x1) in `src/util/`

Unit `src/util/` comprises three files (`44` LOC total): `src/util/format.js`, `src/util/validate.js`, and `src/util/mongoose.js`. `rust-anything analyze` identifies `4` bridgeable exports: `formatSlug`, `validateEmail`, `validatePassword`, and `validateConfirmPassword`.

### 1.1 `formatSlug` (`src/util/format.js:1-14`)

#### Exact Current Node.js Behavior

Source (`src/util/format.js:1-12`):

```js
const formatSlug = (str) => {
  return str
    .normalize("NFD")                // line 3: Unicode Canonical Decomposition (UAX #15)
    .replace(/[\u0300-\u036f]/g, "") // line 4: strip Combining Diacritical Marks block only
    .replace(/đ/g, "d")              // line 5: U+0111 -> "d"
    .replace(/Đ/g, "d")              // line 6: U+0110 -> "d"
    .toLowerCase()                   // line 7: Unicode Default Case Conversion
    .trim()                          // line 8: strip ECMA-262 WhiteSpace + LineTerminator
    .replace(/[^a-z0-9\s-]/g, "")    // line 9: strip non-[a-z0-9-], keeping ECMA-262 \s
    .replace(/\s+/g, "-")            // line 10: collapse ECMA-262 \s runs into "-"
    .replace(/-+/g, "-");            // line 11: collapse "-" runs into "-"
};
```

* **Caller:** `src/app/controllers/PostsController.js:40` calls `formatSlug(req.params.slug)` for `GET /posts/:slug` lookup (`Post.findOne({ slug: formatSlug(req.params.slug) })`). Note that `Post` creation itself generates slugs via `mongoose-slug-generator@1.0.4` (`speakingurl`, `src/app/models/Post.js:2,28,35-40`), not `formatSlug`.
* **Input validation:** Invoking `.normalize("NFD")` directly on `str` throws a `TypeError` for `null` (`Cannot read properties of null (reading 'normalize')`), `undefined` (`Cannot read properties of undefined (reading 'normalize')`), numbers (`str.normalize is not a function`), and plain objects (`str.normalize is not a function`), verified on Node `v24.20.0`.
* **NFD decomposition (`src/util/format.js:3`):** Governed by [ECMA-262 `String.prototype.normalize`](https://tc39.es/ecma262/#sec-string.prototype.normalize) using V8's bundled ICU `78.3` (Unicode `17.0`). All precomposed Vietnamese vowels with tones, circumflexes, breves, and horns (`ơ` -> `o` + `U+031B`, `ư` -> `u` + `U+031B`, `ệ` -> `e` + `U+0302` + `U+0323`, etc.) decompose to base ASCII `[A-Za-z]` plus combining marks inside `U+0300..=U+036F`. `đ` (`U+0111`) and `Đ` (`U+0110`) have **no** canonical decomposition and require lines 5–6.
* **Whitespace definition (`src/util/format.js:8,9,10`):** Under [ECMA-262 `String.prototype.trim`](https://tc39.es/ecma262/#sec-string.prototype.trim), [`WhiteSpace`](https://tc39.es/ecma262/#sec-white-space), [`LineTerminator`](https://tc39.es/ecma262/#sec-line-terminators), and [`CharacterClassEscape :: s`](https://tc39.es/ecma262/#sec-character-class-escape), BOTH `.trim()` AND RegExp `\s` (even **without** the `/u` flag!) match the **exact same 25 Unicode code points** (verified exhaustively across `U+0000..=U+10FFFF` on Node `v24.20.0`):
  * ASCII controls & space (6): `U+0009` (`\t`), `U+000A` (`\n`), `U+000B` (`\v`), `U+000C` (`\f`), `U+000D` (`\r`), `U+0020` (` `)
  * Unicode `Zs` separators (16): `U+00A0` (NBSP), `U+1680`, `U+2000..=U+200A` (11 spaces), `U+202F`, `U+205F`, `U+3000`
  * Unicode line/paragraph separators (2): `U+2028` (LS), `U+2029` (PS)
  * BOM / ZWNBSP (1): **`U+FEFF`**
  * Explicitly **excluded**: **`U+0085` (NEL)** and `U+180E` (Mongolian Vowel Separator).
* **Case folding (`src/util/format.js:7`):** Exhaustive enumeration over all `U+0080..=U+10FFFF` in Node `v24.20.0` confirms that after steps 3–6 (`.normalize("NFD").replace(/[\u0300-\u036f]/g, "").replace(/đ/g, "d").replace(/Đ/g, "d")`), **zero** non-ASCII characters map to `[a-z0-9\s-]` via Unicode case conversion beyond ASCII `A-Z` -> `a-z`. Special cases resolve in NFD before lowercasing: `İ` (`U+0130`) decomposes to `I` + `U+0307` -> `I` -> `i`; `K` (`U+212A`, Kelvin sign) decomposes to `K` -> `k`; `Å` (`U+212B`, Angstrom sign) decomposes to `A` + `U+030A` -> `A` -> `a`; `ﬁ` (`U+FB01`) has only NFKD (not NFD) decomposition and is stripped at line 9.

#### Exact Whitespace Matrix: ECMA-262 vs Rust `std` / `regex`

| Code Point | Name | JS `.trim()` & `/\s/` | Rust `str::trim()` & `char::is_whitespace()` & `regex` `\s` | Rust `str::trim_ascii()` | Rust `regex` `(?-u)\s` |
| :--- | :--- | :---: | :---: | :---: | :---: |
| `U+0009`, `0A`, `0C`, `0D`, `20` | `\t \n \f \r SP` | Yes | Yes | Yes | Yes |
| `U+000B` | Vertical Tab (`\v`) | **Yes** | **Yes** | **No** | **Yes** |
| **`U+0085`** | **Next Line (NEL)** | **No** | **Yes** (`PropList.txt` `White_Space`) | No | No |
| `U+00A0`, `1680`, `2000..=200A`, `2028`, `2029`, `202F`, `205F`, `3000` | 18 Unicode `Zs`/`Zl`/`Zp` chars | **Yes** | **Yes** | **No** | **No** |
| **`U+FEFF`** | **BOM / ZWNBSP** | **Yes** (`<ZWNBSP>`) | **No** (`Cf`, not `White_Space`) | No | No |

*Primary sources:* [ECMA-262 White Space](https://tc39.es/ecma262/#sec-white-space), [ECMA-262 Line Terminators](https://tc39.es/ecma262/#sec-line-terminators), [Unicode `PropList.txt`](https://www.unicode.org/Public/UCD/latest/ucd/PropList.txt), [Rust `char::is_whitespace`](https://doc.rust-lang.org/std/primitive.char.html#method.is_whitespace), [Rust `str::trim_ascii`](https://doc.rust-lang.org/std/primitive.str.html#method.trim_ascii), [`regex` syntax docs](https://docs.rs/regex/1.13.2/regex/#perl-character-classes-unicode-friendly).

#### Recommended Rust Crates & Feature Flags

Compatible with `rustc 1.100.1` (Rust 2021 or 2024 edition):

1. **Primary (recommended for `src/util/`):**
   ```toml
   [dependencies]
   unicode-normalization = "0.1.26" # default feature: ["std"]; Unicode 17.0.0 tables
   ```
   * Zero regex dependency required if implemented with `is_js_whitespace` below (faster, smaller binary, zero `U+0085`/`U+FEFF` drift, stays well under `rust-anything gate`'s `3x + 50` LOC cap).
   * If regex replacement is explicitly preferred, add `regex = "1.13.2"` (default features: `std`, `perf`, `unicode`; MSRV `1.65.0`) and write the explicit 25-char JS whitespace class rather than `\s`.
2. **Alternative (if full ICU4X `Intl` parity is later needed in the standalone Rust app):**
   ```toml
   [dependencies]
   icu_normalizer = { version = "2.4.0", features = ["compiled_data"] }
   ```
   * `icu_normalizer::DecomposingNormalizerBorrowed::new_nfd().normalize(s)` uses ICU4X CLDR 48+ compiled tables ([docs.rs/icu_normalizer](https://docs.rs/icu_normalizer/latest/icu_normalizer/)). Note `typescript.md:42-44`: V8 uses ICU directly; always verify CJK/Thai/accented inputs against recorded cases.

#### Concrete Rust Mapping (`src/util/format.js`)

```rust
use unicode_normalization::UnicodeNormalization;

/// Exact ECMA-262 `WhiteSpace` + `LineTerminator` (25 code points).
/// Differs from `char::is_whitespace()` on exactly two code points:
/// includes U+FEFF (BOM/ZWNBSP) and excludes U+0085 (NEL).
#[inline]
pub const fn is_js_whitespace(c: char) -> bool {
    matches!(
        c,
        '\u{0009}'..='\u{000D}'
            | '\u{0020}'
            | '\u{00A0}'
            | '\u{1680}'
            | '\u{2000}'..='\u{200A}'
            | '\u{2028}'
            | '\u{2029}'
            | '\u{202F}'
            | '\u{205F}'
            | '\u{3000}'
            | '\u{FEFF}'
    )
}

#[inline]
pub fn js_trim(s: &str) -> &str {
    s.trim_matches(is_js_whitespace)
}

/// Exact port of `src/util/format.js:1-12` (`formatSlug`).
pub fn format_slug(input: &str) -> String {
    // Steps 3-7: NFD -> strip U+0300..=U+036F -> đ/Đ -> d -> lowercase
    let mut normalized = String::with_capacity(input.len());
    for c in input.nfd() {
        match c {
            '\u{0300}'..='\u{036F}' => continue,
            'đ' | 'Đ' => normalized.push('d'),
            other => {
                // Full Unicode lowercase preserves exact intermediate string
                // before `.trim()` (even though non-ASCII letters are dropped next).
                for lc in other.to_lowercase() {
                    normalized.push(lc);
                }
            }
        }
    }

    // Step 8: MUST run BEFORE stripping non-[a-z0-9\s-] (see Trap #1 below).
    let trimmed = js_trim(&normalized);

    // Steps 9-11: keep [a-z0-9-], turn runs of JS whitespace into '-', collapse '-' runs.
    let mut out = String::with_capacity(trimmed.len());
    let mut prev_hyphen = false;
    for c in trimmed.chars() {
        if matches!(c, 'a'..='z' | '0'..='9') {
            out.push(c);
            prev_hyphen = false;
        } else if c == '-' || is_js_whitespace(c) {
            if !prev_hyphen {
                out.push('-');
                prev_hyphen = true;
            }
        }
        // All other chars are deleted (step 9) without resetting `prev_hyphen`,
        // preserving exact adjacency collapsing across steps 9-11.
    }
    out
}
```

> **Equivalence proof for the fused loop (steps 9–11):**
> * `"a ! b"` -> step 9 deletes `!` (`"a  b"`), step 10 collapses spaces (`"a-b"`). Loop keeps `prev_hyphen = true` across `'!'` -> `"a-b"`.
> * `"!   !"` -> step 8 leaves `"!   !"`, step 9 yields `"   "`, steps 10–11 yield `"-"`. Loop emits one `'-'` -> `"-"`.
> * `"🎉 hello 🎉"` -> step 8 leaves `"🎉 hello 🎉"`, step 9 yields `" hello "`, step 10 yields `"-hello-"`. Loop emits `"-hello-"`.

*(If using `regex = "1.13.2"` instead of the fused loop, define `const JS_WS: &str = r"[\u0009-\u000D \u00A0\u1680\u2000-\u200A\u2028\u2029\u202F\u205F\u3000\uFEFF]";` and compile with `std::sync::OnceLock`.)*

#### Semantic Traps (`src/util/format.js`)

1. **`.trim()` ordering before `[^a-z0-9\s-]` (`format.js:8-9`):** In JS, `formatSlug("🎉 hello 🎉")` returns **`"-hello-"`** and `formatSlug("!   !")` returns **`"-"`**, because `.trim()` executes *before* non-alphanumeric characters are removed, exposing inner whitespace that line 10 turns into leading/trailing hyphens. Moving `.trim()` to the end (or trimming after filtering) breaks behavioral parity. Similarly, `formatSlug(" \u0300 hello")` returns `"hello"` because `\u0300` is stripped *before* `.trim()`.
2. **`U+FEFF` (BOM) vs `U+0085` (NEL) divergence (`format.js:8-10`):**
   * `formatSlug("\uFEFFhello\uFEFFworld\uFEFF")` -> JS returns **`"hello-world"`**; naive Rust (`str::trim()` + `regex` `\s`) returns **`"helloworld"`** (neither trims nor replaces `U+FEFF`).
   * `formatSlug("\u0085hello\u0085world\u0085")` -> JS returns **`"helloworld"`**; naive Rust returns **`"hello-world"`** (both trims and replaces `U+0085`).
3. **Disabling Unicode mode `(?-u)` breaks `\s` (`format.js:9-10`):** Unlike `\w` and `\d`, JS `\s` is **always Unicode-aware** even without `/u`. Using `(?-u)` in Rust `regex` shrinks `\s` to 6 ASCII chars, causing `formatSlug("hello\u00A0world\u3000test")` to return `"helloworldtest"` instead of JS's **`"hello-world-test"`**.
4. **Lookalike `Đ` characters (`format.js:5-6`):** Only Vietnamese `đ` (`U+0111`) and `Đ` (`U+0110`) map to `"d"`. Visually identical Icelandic `Ð` (`U+00D0`, ETH) and `Ɖ` (`U+0189`) do not decompose in NFD and are stripped (`formatSlug("Ð vs Đ")` -> `"-vs-d"`).
5. **Combining marks outside `U+0300..=U+036F` (`format.js:4`):** Line 4 strips only the Combining Diacritical Marks block. Marks like `U+20D0` survive line 4 and are dropped at line 9 (affecting `.trim()` if placed at string boundaries before whitespace, e.g. `"\u20D0 hello"` -> `"-hello"`).
6. **Lone surrogates (`format.js:1-12`):** Verified on Node `v24.20.0`: `formatSlug("A\uD800B")` returns `"ab"` (lone surrogate passes through NFD untouched and is deleted by `[^a-z0-9\s-]`). Under `rust-anything`'s generated bridge guard (`typescript.md:40-41`), a lone surrogate throws `TypeError` instead; see Section 3.2.
7. **Non-string inputs (`format.js:2-3`):** `formatSlug(null)` / `formatSlug(undefined)` / `formatSlug(123)` throw `TypeError`. If recorded with `record --messages`, exact V8 error messages differ from default `napi-rs` validation messages.

---

### 1.2 `validateEmail`, `validatePassword`, `validateConfirmPassword` (`src/util/validate.js:1-26`)

> **Dead-code observation:** Recursive search across `src/**/*.js` confirms `src/util/validate.js` is **not imported by any controller or route** (including `UserController.js`, which never validates email format, password complexity, or `confirmPassword === password`). It is nonetheless 3 of the 4 bridgeable exports in Wave 0 `start_here` unit `src/util/`.

#### Exact Current Node.js Behavior

1. **`validateEmail(email)` (`src/util/validate.js:1-4`):**
   ```js
   const validRegex = /^[^\s@]+@[^\s@]+\.[^\s@]+$/;
   return validRegex.test(email);
   ```
   * Calls [ECMA-262 `RegExp.prototype.test`](https://tc39.es/ecma262/#sec-regexp.prototype.test), which coerces `email` via [`ToString(email)`](https://tc39.es/ecma262/#sec-tostring): `null` -> `"null"` (`false`), `undefined` -> `"undefined"` (`false`), `123` -> `"123"` (`false`), `{ toString: () => "x@y.z" }` -> `"x@y.z"` (**`true`**).
   * `\s` is ECMA-262's 25-char set: rejects `U+00A0` (`"a\u00A0b@c.com"` -> `false`) and `U+FEFF` (`"a\uFEFFb@c.com"` -> `false`), **accepts** `U+0085` (`"a\u0085b@c.com"` -> **`true`**).
   * Without `/m`, `^` and `$` match only start/end of the entire string (so `"a@b.com\n"` -> `false`, `"a@b.com\r"` -> `false`, `"a@b.com\u2028"` -> `false`).
   * Note: the final segment `[^\s@]+` allows additional dots (`"user@domain.co.jp"` -> `true`), and the first segment allows dots too (`"a.b@c.d"` -> `true`); exactly one `@` is required because none of the three segments may contain `@`.

2. **`validatePassword(password)` (`src/util/validate.js:6-13`):**
   ```js
   const validRegex =
     /^(((?=.*[A-Za-z])(?=.*\d))|((?=.*[a-z])(?=.*[A-Z]))|((?=.*[A-Za-z])(?=.*[![\]¥"#$%&'()\-^@;:,.\\_/=~|`{+*}<>?]))|((?=.*\d)(?=.*[![\]¥"#$%&'()\-^@;:,.\\_/=~|`{+*}<>?])))[A-Za-z\d[![\]¥"#$%&'()\-^@;:,.\\_/=~|`{+*}<>?]{8,}$/;
   if (!validRegex.test(password) || password.length > 20) {
     return false;
   }
   return true;
   ```
   * **Exact character class enumeration** (verified over `U+0000..=U+FFFF` on Node `v24.20.0`):
     * `[A-Za-z]`: 52 ASCII letters.
     * `\d`: Under [ECMA-262 `CharacterClassEscape :: d`](https://tc39.es/ecma262/#sec-character-class-escape), `\d` is **strictly ASCII `[0-9]`** (with or without `/u`). `"abcdefg١"` (`U+0661`, Arabic-Indic digit 1) returns **`false`**.
     * Symbol class `` [![\]¥"#$%&'()\-^@;:,.\\_/=~|`{+*}<>?] ``: **exactly 33 characters** — all 32 ASCII punctuation characters (`char::is_ascii_punctuation()` in Rust `std`: `U+0021..=U+002F`, `U+003A..=U+0040`, `U+005B..=U+0060`, `U+007B..=U+007E`) **plus** `¥` (`U+00A5`). Space (`U+0020`) is the only printable ASCII character excluded.
   * **Algebraic equivalence of the 4 lookahead branches:** Letting $L$ = has `[a-z]`, $U$ = has `[A-Z]`, $D$ = has `[0-9]`, $S$ = has symbol:
     $$((L \lor U) \land D) \lor (L \land U) \lor ((L \lor U) \land S) \lor (D \land S) \iff (L \land U) \lor (L \land D) \lor (U \land D) \lor (L \land S) \lor (U \land S) \lor (D \land S)$$
     That is: **at least 2 of the 4 classes `{lower, upper, digit, symbol}` must appear**, and every character in the string must belong to the union of those 4 classes, with length `>= 8`.
   * **Length check (`src/util/validate.js:9`):** `password.length > 20` measures **UTF-16 code units** on the original `password` value (not UTF-8 bytes!). Because `¥` (`U+00A5`) is 1 UTF-16 code unit (2 UTF-8 bytes), `"a".repeat(19) + "¥"` has `.length === 20` (**`true`**) while `"a".repeat(20) + "¥"` has `.length === 21` (**`false`**).
   * **Non-string coercion (`src/util/validate.js:9`):** Because `!validRegex.test(password)` runs first with short-circuit `||`:
     * `null`, `undefined`, `12345678` all fail `validRegex.test(...)` and return **`false`** without throwing `TypeError` on `.length`.
     * `{ toString: () => "A".repeat(25) + "1" }` passes `validRegex.test(...)`, then `password.length` is `undefined`, and `undefined > 20` evaluates to `false`, so JS returns **`true`** despite 26 characters!

3. **`validateConfirmPassword(confirmPassword, password)` (`src/util/validate.js:15-20`):**
   ```js
   if (confirmPassword !== password) { return false; }
   return true;
   ```
   * Uses [ECMA-262 `IsStrictlyEqual`](https://tc39.es/ecma262/#sec-isstrictlyequal) (`!==`): no type coercion (`"1" !== 1` -> `false`, `null !== undefined` -> `false`), `NaN !== NaN` -> `false`, `-0 === +0` -> `true`, and distinct lone surrogates (`"a\uD800" !== "a\uD801"`) -> `false`.

#### Recommended Rust Crates & Feature Flags

* **Primary recommendation (zero regex crates!):** Pure-Rust linear-time predicates using `std` only (`0` external crates, `O(n)` guaranteed, zero ReDoS, zero `fancy-regex` backtracking error handling, zero `OnceLock` boilerplate).
* **If regex crates are explicitly required:**
  * `validateEmail` (`src/util/validate.js:2`): `regex = "1.13.2"` (default features: `std`, `perf`, `unicode`; MSRV `1.65.0`) with the explicit 25-char ECMA-262 whitespace class.
  * `validatePassword` (`src/util/validate.js:8`): **`regex` CANNOT compile this pattern** (returns `regex::Error::Syntax` on lookaheads `(?=...)`). Requires `fancy-regex = "0.20.2"` (default features: `std`, `perf`, `unicode`) **AND** mandatory pattern rewrites (`\d` -> `[0-9]`, unescaped `[` -> `\[`).

#### Concrete Rust Mapping (`src/util/validate.js`)

**Recommended pure-Rust linear-time implementation:**

```rust
use crate::format::is_js_whitespace; // 25 ECMA-262 whitespace code points

/// Exact port of `src/util/validate.js:1-4` (`/^[^\s@]+@[^\s@]+\.[^\s@]+$/`)
/// for string inputs.
pub fn validate_email_str(email: &str) -> bool {
    let mut parts = email.split('@');
    let (Some(local), Some(domain), None) = (parts.next(), parts.next(), parts.next()) else {
        return false;
    };
    if local.is_empty() || local.chars().any(is_js_whitespace) {
        return false;
    }
    // Domain must match `[^\s@]+\.[^\s@]+`: zero JS whitespace, and at least one '.'
    // strictly between the first and last characters (so ".b.c", "a.b.", and "..." all match!).
    if domain.chars().any(is_js_whitespace) {
        return false;
    }
    let mut chars = domain.chars();
    let (Some(_first), Some(_last)) = (chars.next(), chars.next_back()) else {
        return false;
    };
    chars.any(|c| c == '.')
}

/// Exact port of `src/util/validate.js:6-13` for string inputs.
/// Zero-allocation O(n), equivalent to the 4 lookaheads + char class + UTF-16 length <= 20.
pub fn validate_password_str(password: &str) -> bool {
    let mut char_count: usize = 0; // All allowed chars are BMP -> chars == UTF-16 units
    let mut has_lower = false;
    let mut has_upper = false;
    let mut has_digit = false;
    let mut has_symbol = false;

    for c in password.chars() {
        char_count += 1;
        if char_count > 20 {
            return false;
        }
        if c.is_ascii_lowercase() {
            has_lower = true;
        } else if c.is_ascii_uppercase() {
            has_upper = true;
        } else if c.is_ascii_digit() {
            has_digit = true;
        } else if c.is_ascii_punctuation() || c == '¥' {
            has_symbol = true;
        } else {
            return false;
        }
    }

    let classes = (has_lower as u8)
        + (has_upper as u8)
        + (has_digit as u8)
        + (has_symbol as u8);
    char_count >= 8 && classes >= 2
}
```

**Equivalent `fancy-regex = "0.20.2"` pattern (only if regex parity is mandated):**

```rust
// Mandatory fixes compared to JS literal in src/util/validate.js:8:
// 1. Replace `\d` with `[0-9]` (Rust Unicode `\d` matches 700+ `\p{Nd}` digits!)
// 2. Escape `[` inside `[...]` as `\[` (`regex-syntax` parses unescaped `[` as nested class!)
// 3. Use `password.chars().count() > 20` (or `.encode_utf16().count()`), NEVER `password.len() > 20`!
const PASSWORD_PATTERN: &str = concat!(
    r"^(",
    r"((?=.*[A-Za-z])(?=.*[0-9]))|",
    r"((?=.*[a-z])(?=.*[A-Z]))|",
    r#"((?=.*[A-Za-z])(?=.*[!\[\]¥"#$%&'()\-^@;:,.\\_/=~|`{+*}<>?]))|"#,
    r#"((?=.*[0-9])(?=.*[!\[\]¥"#$%&'()\-^@;:,.\\_/=~|`{+*}<>?]))"#,
    r#")[A-Za-z0-9!\[\]¥"#$%&'()\-^@;:,.\\_/=~|`{+*}<>?]{8,}$"#
);
```

#### Semantic Traps (`src/util/validate.js`)

1. **`regex` crate cannot compile `validate.js:8`:** Lookaheads `(?=...)` are intentionally unsupported by `regex` ([docs.rs/regex](https://docs.rs/regex/1.13.2/regex/#syntax)). Only `fancy-regex` (backtracking engine, `is_match` returns `Result<bool, fancy_regex::Error>`) or a manual linear scan works.
2. **Unescaped `[` inside character class (`validate.js:8`):** `[![\]...]` is valid in non-`v` JS RegExp (literal `[`), but **fails to parse** in Rust `regex` / `fancy-regex` because `regex-syntax` reserves unescaped `[` inside `[...]` for nested character class set operations (`[a-z&&[^bc]]`, [docs.rs/regex-syntax](https://docs.rs/regex/1.13.2/regex/#character-classes)). Must escape as `\[`.
3. **Unicode `\d` in Rust vs ASCII `\d` in JS (`validate.js:8`):** In Rust `regex` and `fancy-regex` (Unicode mode on by default), `\d` matches Unicode `\p{Nd}` (e.g., Arabic-Indic `١` `U+0661`, fullwidth `１` `U+FF11`). In JS, `\d` is **always** `[0-9]`. Naive `fancy-regex` porting accepts `"abcdefg١"` (`true`), whereas Node `v24.20.0` rejects it (`false`).
4. **UTF-8 `.len()` vs UTF-16 `.length` on `¥` (`validate.js:9`):** `¥` (`U+00A5`) is 2 bytes in UTF-8 and 1 code unit in UTF-16. `"aaaaaaaaaaaaaaaaaaa¥"` (19 `'a'` + `'¥'`) passes JS (`length === 20`), but fails naive Rust `password.len() > 20` (`21 > 20`).
5. **JS `\s` vs Rust `\s` in `validateEmail` (`validate.js:2`):**
   * `"a\u0085b@c.com"`: JS -> **`true`**; Rust default `regex` `\s` -> **`false`**.
   * `"a\uFEFFb@c.com"`: JS -> **`false`**; Rust default `regex` `\s` -> **`true`**.
   * `"a\u00A0b@c.com"`: JS -> **`false`**; Rust `(?-u)` `\s` -> **`true`**.
6. **`.` (dot) semantics (`validate.js:8`):** In JS (without `/s`), `.` excludes all 4 `LineTerminator` chars (`\n`, `\r`, `\u2028`, `\u2029`); in Rust `regex`/`fancy-regex` (without `(?s)`), `.` excludes only `\n`. In `validate.js:8`, the anchored body class rejects all 4 line terminators anyway, so full-string matching agrees, but reusing `.` sub-patterns elsewhere will diverge on `\r`, `U+2028`, `U+2029`.
7. **JS `$` vs Rust `$`:** Without `/m` / `(?m)`, BOTH JS and Rust match `$` strictly at end-of-text (neither matches before a trailing `\n`, unlike Perl/Python/Ruby). Verified: `"a@b.com\n"` and `"abcdefg1\n"` return `false` in Node `v24.20.0`.
8. **Coercion traps on `validateEmail`, `validatePassword`, `validateConfirmPassword`:** Detailed in Section 3.1 (`napi-rs` throws `TypeError` on `null`/`undefined`/numbers unless bridged with `Unknown`).

---

### 1.3 `mongooseToObject` & `multiplemongooseToObject` (`src/util/mongoose.js:1-8`)

* **Current Node.js behavior (`src/util/mongoose.js:1-8`):**
  ```js
  multiplemongooseToObject: function (mongoose) {
      return mongoose.map(mongoose => mongoose.toObject());
  },
  mongooseToObject: function (mongoose) {
      return mongoose ? mongoose.toObject() : mongoose;
  }
  ```
  Calls Mongoose `Document.prototype.toObject()` (`node_modules/mongoose/lib/document.js:4128`), converting hydrated Mongoose `Document` instances into plain JS objects.
* **Why `rust-anything analyze` skips them for `napi-rs` bridging:** `src/util/` reports `exports: 4, bridgeable: 4` (only `format.js` + `validate.js`). Per `typescript.md:26` and `rust-anything/SKILL.md:107`, exports that accept JS class instances or invoke methods/callbacks stay in JS during `napi-rs` bridging and disappear cleanly during standalone Rust lift (`mongodb` + `serde` structs).
* **Semantic Traps:**
  * `mongooseToObject(null)` returns `null` (any falsy value — `null`, `undefined`, `false`, `0`, `""`, `NaN` — is returned unchanged without calling `.toObject()`). `PostsController.js:42-45` accidentally relies on this when a post is not found (missing `return` after `res.status(404).json(...)` falls through into `res.json(mongooseToObject(null))`, triggering `ERR_HTTP_HEADERS_SENT`).
  * `multiplemongooseToObject(null)` or `multiplemongooseToObject(undefined)` throws `TypeError` (`.map` on nullish).

---

## 2. `string-offsets` Risks in `PostsController.js:18` & `passport.js:44`

### 2.1 Pagination Slice (`src/app/controllers/PostsController.js:7-34`)

> **Important clarification:** `rust-anything analyze` flags `PostsController.js:18` as `string-offsets` (`severity: high`) because static AST analysis sees `.slice(startIndex, endIndex)`. At runtime, `posts` is an **`Array`** returned by `await Post.find().sort({ createdAt: -1 })` (`PostsController.js:10`), so line 18 executes **`Array.prototype.slice`** ([ECMA-262 23.1.3.26](https://tc39.es/ecma262/#sec-array.prototype.slice)), not `String.prototype.slice`.
>
> **Exact expression check (`PostsController.js:15-18`):** Actual code computes `endIndex = startIndex + perPage` (NOT `currentPage * perPage`):
> ```js
> const { pageNumber, pageSize } = req.query;
> const posts = await Post.find().sort({ createdAt: -1 });
> const currentPage = Number(pageNumber);
> const perPage = Number(pageSize);
> const totalItems = posts.length;
> const totalPage = Math.ceil(totalItems / perPage);
> const startIndex = (currentPage - 1) * perPage;
> const endIndex = startIndex + perPage;
> const paggingData = posts.slice(startIndex, endIndex);
> if (pageNumber && pageSize) {
>   res.json({ posts: paggingData, totalPosts: posts.length, totalPage, currentPage });
> } else {
>   res.json({ posts: posts });
> }
> ```

#### Exact Current Node.js Behavior

* **Query parsing (`express@5.1.0`):** `node_modules/express/lib/application.js:97` defaults `'query parser'` to `'simple'` (`querystring.parse`, `node_modules/express/lib/utils.js:169-170`). Each query value in `req.query` is `string | string[] | undefined` (duplicate `?pageNumber=1&pageNumber=2` yields `["1", "2"]`).
* **Branch condition (`PostsController.js:19`):** `if (pageNumber && pageSize)` checks JS truthiness of the raw query values, **not** `currentPage`/`perPage`. `"0"`, `" "`, `"-1"`, `"abc"`, and `["1","2"]` are all **truthy**; only `undefined` and `""` take the `else` branch.
* **Empirical parity table (5 posts `["p0","p1","p2","p3","p4"]`, verified on Node `v24.20.0`):**

| `req.query` (`pageNumber`, `pageSize`) | `currentPage`, `perPage` | `startIndex`, `endIndex` | `posts.slice(...)` | Exact JSON Wire Response |
| :--- | :--- | :--- | :--- | :--- |
| `{}` or `("", "2")` | `NaN`, `2` | `NaN`, `NaN` | `[]` (unused) | `{"posts":["p0","p1","p2","p3","p4"]}` (`else` branch) |
| `("1", "2")` | `1`, `2` | `0`, `2` | `["p0","p1"]` | `{"posts":["p0","p1"],"totalPosts":5,"totalPage":3,"currentPage":1}` |
| `("4", "2")` (out-of-bounds) | `4`, `2` | `6`, `8` | `[]` | `{"posts":[],"totalPosts":5,"totalPage":3,"currentPage":4}` |
| **`("0", "2")`** | `0`, `2` | **`-2`, `0`** | **`[]`** | `{"posts":[],"totalPosts":5,"totalPage":3,"currentPage":0}` |
| **`("-1", "2")`** | `-1`, `2` | **`-4`, `-2`** | **`["p1","p2"]`** | `{"posts":["p1","p2"],"totalPosts":5,"totalPage":3,"currentPage":-1}` |
| **`("-2", "2")`** | `-2`, `2` | **`-6`, `-4`** | **`["p0"]`** | `{"posts":["p0"],"totalPosts":5,"totalPage":3,"currentPage":-2}` |
| **`("1", "-2")`** | `1`, `-2` | **`-0`, `-2`** | **`["p0","p1","p2"]`** | `{"posts":["p0","p1","p2"],"totalPosts":5,"totalPage":-2,"currentPage":1}` |
| **`("2", "-2")`** | `2`, `-2` | **`-2`, `-4`** | **`[]`** | `{"posts":[],"totalPosts":5,"totalPage":-2,"currentPage":2}` |
| **`("1", "0")`** | `1`, `0` | `0`, `0` | `[]` | `{"posts":[],"totalPosts":5,"totalPage":null,"currentPage":1}` (`Infinity` -> `null`) |
| **`("1", "0")` (0 posts)** | `1`, `0` | `0`, `0` | `[]` | `{"posts":[],"totalPosts":0,"totalPage":null,"currentPage":1}` (`0/0 = NaN` -> `null`) |
| **`("abc", "2")`** | `NaN`, `2` | `NaN`, `NaN` | `[]` | `{"posts":[],"totalPosts":5,"totalPage":3,"currentPage":null}` |
| **`(" ", "2")`** | `0`, `2` | `-2`, `0` | `[]` | `{"posts":[],"totalPosts":5,"totalPage":3,"currentPage":0}` |
| **`("1.9", "2")`** | `1.9`, `2` | `1.8`, `3.8` | **`["p1","p2"]`** | `{"posts":["p1","p2"],"totalPosts":5,"totalPage":3,"currentPage":1.9}` |
| **`("0.5", "10")`** | `0.5`, `10` | **`-5`, `5`** | **All 5 posts!** | `{"posts":["p0",...,"p4"],"totalPosts":5,"totalPage":1,"currentPage":0.5}` |
| **`("1", "Infinity")`** | `1`, `Inf` | **`NaN`, `NaN`** | `[]` | `{"posts":[],"totalPosts":5,"totalPage":0,"currentPage":1}` |
| **`(["1","2"], "2")`** | `NaN`, `2` | `NaN`, `NaN` | `[]` | `{"posts":[],"totalPosts":5,"totalPage":3,"currentPage":null}` |

#### Recommended Rust Crates & Feature Flags

No external crate is needed for the slice math (pure `std` `f64` + `usize`). For HTTP JSON responses in the standalone Rust lift:
```toml
[dependencies]
serde = { version = "1", features = ["derive"] }
serde_json = "1"
```

#### Concrete Rust Mapping (`PostsController.js:11-25`)

```rust
use crate::util::format::js_trim;

/// ECMA-262 7.1.5 `ToIntegerOrInfinity` for an `f64` input.
#[inline]
pub fn js_to_integer_or_infinity(n: f64) -> f64 {
    if n.is_nan() || n == 0.0 {
        0.0
    } else if n.is_infinite() {
        n
    } else {
        // Truncate toward zero (NOT `floor()`! `-1.9 -> -1.0`).
        n.trunc()
    }
}

/// ECMA-262 23.1.3.26 `Array.prototype.slice(start, end)` bounds on a slice of length `len`.
/// Never panics for negative, NaN, infinite, fractional, or inverted bounds.
pub fn js_slice_bounds(len: usize, start: f64, end: f64) -> std::ops::Range<usize> {
    let len_f = len as f64;
    let resolve = |raw: f64| -> usize {
        let rel = js_to_integer_or_infinity(raw);
        if rel == f64::NEG_INFINITY {
            0
        } else if rel < 0.0 {
            (len_f + rel).max(0.0) as usize
        } else {
            rel.min(len_f) as usize
        }
    };
    let k = resolve(start);
    let final_idx = resolve(end);
    if final_idx <= k { 0..0 } else { k..final_idx }
}

/// ECMA-262 `Number(str)` (`StringToNumber`) for query string inputs.
pub fn js_string_to_number(s: &str) -> f64 {
    let trimmed = js_trim(s);
    if trimmed.is_empty() {
        return 0.0; // `Number("") === 0`, `Number(" ") === 0`
    }
    match trimmed {
        "Infinity" | "+Infinity" => f64::INFINITY,
        "-Infinity" => f64::NEG_INFINITY,
        _ => {
            // Reject Rust's case-insensitive "inf"/"infinity"/"nan" spellings that JS rejects!
            if trimmed.eq_ignore_ascii_case("inf")
                || trimmed.eq_ignore_ascii_case("+inf")
                || trimmed.eq_ignore_ascii_case("-inf")
                || trimmed.eq_ignore_ascii_case("infinity")
                || trimmed.eq_ignore_ascii_case("+infinity")
                || trimmed.eq_ignore_ascii_case("-infinity")
                || trimmed.eq_ignore_ascii_case("nan")
                || trimmed.eq_ignore_ascii_case("+nan")
                || trimmed.eq_ignore_ascii_case("-nan")
            {
                return f64::NAN;
            }
            // Note: JS also accepts `0x`/`0b`/`0o` prefixed integers (`Number("0x10") === 16`).
            trimmed.parse::<f64>().unwrap_or(f64::NAN)
        }
    }
}

/// Serialize a JS `Number` (`f64`) identically to V8 `JSON.stringify`:
/// - `NaN` / `±Infinity` -> `null`
/// - `-0.0` -> `0` (NOT `-0.0`)
/// - Integral finite values in safe integer range -> integer `1` (NOT `1.0`)
pub fn serialize_js_number<S: serde::Serializer>(v: &f64, s: S) -> Result<S::Ok, S::Error> {
    if !v.is_finite() {
        return s.serialize_none();
    }
    if *v == 0.0 {
        return s.serialize_i64(0);
    }
    if v.fract() == 0.0 && *v >= -9_007_199_254_740_991.0 && *v <= 9_007_199_254_740_991.0 {
        return s.serialize_i64(*v as i64);
    }
    s.serialize_f64(*v)
}
```

#### Semantic Traps (`PostsController.js` & `UserController.js`)

1. **Rust slice indexing panics on negative / out-of-bounds / inverted ranges:** `&posts[start..end]` panics if `start > end`, `end > posts.len()`, or if `usize` underflows on `(page - 1) * per_page` when `page == 0`. JS `Array.prototype.slice` clamps and wraps silently.
2. **Negative `pageNumber` or `pageSize` wraps from the end in JS:** `pageNumber=-1, pageSize=2` returns `posts[1..3]` (not `[]`), and `pageNumber=1, pageSize=-2` returns `posts[0..3]`! During `rust-anything` parity porting, preserve this behavior; only harden pagination validation in a separate post-gate change (`SKILL.md:127-129`).
3. **Truncation toward zero vs `.floor()`:** `ToIntegerOrInfinity(-1.9)` is `-1` (verified: `[0,1,2,3,4].slice(-1.9, 4)` returns `[]`), whereas `(-1.9_f64).floor()` is `-2` (would return `[3]`).
4. **`startIndex + perPage` vs `currentPage * perPage`:** For `currentPage = 1, perPage = Infinity`, `(1 - 1) * Infinity = NaN`, so `endIndex = NaN + Infinity = NaN` (returns `[]`). Using `currentPage * perPage` would yield `endIndex = Infinity` (`slice(NaN, Infinity)` -> returns ALL posts!).
5. **Division by zero (`perPage = 0`):** Rust integer `total_items / 0` panics; JS `f64` produces `Infinity` (or `NaN` for `0 / 0`), which `res.json` serializes as JSON `null`.
6. **Rust `str::parse::<f64>()` vs JS `Number(s)`:** Rust's `f64::from_str` accepts `"inf"`, `"infinity"`, `"NaN"` (case-insensitive) and rejects `""`, `" "`, and `"0x10"`. JS `Number()` rejects `"inf"` / `"infinity"` (case-sensitive `"Infinity"` only) and accepts `""` (`0`), `" "` (`0`), and `"0x10"` (`16`).
7. **`serde_json` wire formatting of `f64`:** `serde_json::to_string(&1.0_f64)` emits `"1.0"` and `serde_json::to_string(&-0.0_f64)` emits `"-0.0"`, whereas V8 `JSON.stringify` emits `"1"` and `"0"`. (Both emit `"null"` for `NaN` and `±Infinity`; `serde_json::Number::from_f64` returns `None` for non-finite values, [docs.rs/serde_json](https://docs.rs/serde_json/latest/serde_json/struct.Number.html#method.from_f64).)
8. **Pre-existing missing-`return` controller bugs (relevant to Wave 1 whole-app parity):**
   * `src/app/controllers/PostsController.js:42-45`: `if (!postItem) { res.status(404).json(...); }` lacks `return`, falling through to `res.json(mongooseToObject(null))` -> throws `ERR_HTTP_HEADERS_SENT`.
   * `src/app/controllers/UserController.js:20-38`: Both validation `if` blocks (`lines 29-32` and `lines 34-38`) lack `return`, falling through to `bcrypt.hash(password, 10)` and `User.create(...)` even after sending `400`. Also `UserController.js` never invokes `src/util/validate.js`.

---

### 2.2 OIDC Random Password Generation (`src/config/passport.js:44`)

> **Primary-source correction:** Actual `src/config/passport.js:44` calls **`.slice(-10)` and `.slice(-2)`** (not `.slice(-8)`), which is why `rust-anything analyze` flags `string-offsets` with `count: 2`, plus `number-semantics` (`count: 2`) and `clock-and-random` (`count: 2`):
> ```js
> // src/config/passport.js:44-46
> const randomPassword = Math.random().toString(36).slice(-10) + Math.random().toString(36).toUpperCase().slice(-2) + '!';
> const bcrypt = require('bcrypt');
> const hashedPassword = await bcrypt.hash(randomPassword, 10);
> ```

#### Exact Current Node.js Behavior

* **`Math.random()`:** Returns an IEEE-754 `f64` in `[0.0, 1.0)` from V8's non-cryptographic xorshift128+ PRNG.
* **`Number.prototype.toString(36)` ([ECMA-262 21.1.3.6](https://tc39.es/ecma262/#sec-number.prototype.tostring)):** Formats the float in radix 36 using ASCII `[0-9a-z.]` only (so 1 UTF-16 code unit == 1 UTF-8 byte; UTF-16 vs UTF-8 offsets never diverge for `toString(36)` output).
  * Length is **variable**, not fixed! Verified empirically on Node `v24.20.0`:
    * `(0).toString(36)` -> `"0"` (len `1`) -> `.slice(-10)` = `"0"`, `.toUpperCase().slice(-2)` = `"0"`
    * `(0.5).toString(36)` -> `"0.i"` (len `3`) -> `.slice(-10)` = `"0.i"`, `.toUpperCase().slice(-2)` = `".I"`
    * `(0.25).toString(36)` -> `"0.9"` (len `3`) -> `.slice(-10)` = `"0.9"`, `.toUpperCase().slice(-2)` = `".9"`
    * `(1e-16).toString(36)` -> `"0.0000000000d5u67yzt1xa"` (len `23`) -> `.slice(-10)` = `"5u67yzt1xa"`
    * Across **100,000** live `Math.random().toString(36)` calls in Node `v24.20.0`: `minLen = 9`, `maxLen = 16`; **`814` times (`0.814%`) `.slice(-10)` contained `'.'`** (when total length was `<= 11`), and **`1` time `.slice(-10)` returned fewer than 10 characters** (`len = 9`)!
* **`String.prototype.slice(-n)` ([ECMA-262 22.1.3.22](https://tc39.es/ecma262/#sec-string.prototype.slice)):** Resolves `start = max(len - n, 0)`, never panicking when `len < n`.
* **Secondary string operations in `src/config/passport.js`:**
  * `passport.js:15`: `process.env.AUTHENTIK_ISSUER.trim().replace(/\/+$/, "")` — uses JS Unicode `.trim()` (`is_js_whitespace`) then strips trailing ASCII `'/'` (maps to `js_trim(&issuer).trim_end_matches('/')`).
  * `passport.js:35`: `email.split('@')[0]` — throws `TypeError` if `email` is `undefined` (missing in Authentik profile).

#### Recommended Rust Crates & Feature Flags

* **For standalone Rust app lift (recommended post-gate security fix, requires user approval):**
  ```toml
  [dependencies]
  rand = "0.10.4" # default features include std, std_rng, thread_rng (ChaCha12 CSPRNG)
  ```
  *(Note: `rand` 0.9/0.10 renamed `rand::thread_rng()` -> `rand::rng()` and `rand::distributions::{Alphanumeric, DistString}` -> `rand::distr::{Alphanumeric, SampleString}`, [docs.rs/rand](https://docs.rs/rand/0.10.4/rand/distr/struct.Alphanumeric.html).)*
* **For `rust-anything` deterministic parity (`record --pin-clock`, `typescript.md:49-50`):** Pure `std` helper reading pinned `f64` values from `src/port/pinned.rs` with `saturating_sub`.

#### Concrete Rust Mapping (`passport.js:44` & `passport.js:15`)

```rust
// Option A: Exact parity with `s.slice(-n)` on ASCII `toString(36)` output (no underflow panic!)
#[inline]
pub fn js_ascii_slice_tail(s: &str, n: usize) -> &str {
    &s[s.len().saturating_sub(n)..]
}

// Option B: Post-gate standalone Rust lift (CSPRNG, fixed 13-char password, no '.' leak,
// always meets complexity & well under bcrypt's 72-byte limit).
// Requires explicit user sign-off as a deliberate behavior/security improvement.
pub fn generate_sso_placeholder_password() -> String {
    use rand::distr::{Alphanumeric, SampleString};
    let mut rng = rand::rng();
    let mut pw = Alphanumeric.sample_string(&mut rng, 12);
    pw.push('!');
    pw
}

// passport.js:15 exact mapping:
pub fn normalize_issuer_url(raw: &str) -> &str {
    crate::util::format::js_trim(raw).trim_end_matches('/')
}
```

#### Semantic Traps (`src/config/passport.js`)

1. **Integer underflow panic on `&s[s.len() - 10..]`:** Because `Math.random().toString(36)` can be shorter than 10 bytes (`"0"`, `"0.i"`, and ~1 in 100k random draws have len 9), naive `&s[s.len() - 10..]` panics in Rust. Always use `s.len().saturating_sub(10)`.
2. **Literal `'.'` leaking into the password (`~0.81%` of draws):** Whenever trailing base-36 zeros truncate `toString(36)` to `<= 11` chars, `.slice(-10)` includes the decimal point (and `"0."` at `<= 10` chars).
3. **`Number.prototype.toString(36)` has no direct Rust `std` equivalent:** Rust's `format!` only supports decimal/hex/octal/binary for integers, and has no arbitrary-radix `f64` formatter. Exact parity under `record --pin-clock` requires implementing shortest-round-trip radix-36 float formatting (ECMA-262 `Number::toString`); because `passport.js:44-46` immediately hashes the value with `bcrypt.hash(randomPassword, 10)` and never returns or compares it, replacing it with `rand::distr::Alphanumeric` during whole-app lift is strongly preferable once approved.
4. **`rand` 0.8 vs 0.9/0.10 API breaks:** Code examples using `rand::thread_rng()` or `rand::distributions::DistString` fail to compile on `rand = "0.10.4"`. Use `rand::rng()` and `rand::distr::{Alphanumeric, SampleString}`.
5. **Non-cryptographic PRNG (`Math.random()`):** `Math.random()` is predictable; `rand::rng()` in Rust is CSPRNG-backed (ChaCha12). Note this in `known-diffs.jsonl` only if lifting with user approval.

---

## 3. `napi-rs` Bridge Gotchas for `src/util/` (Wave 0 `start_here` Unit)

`rust-anything analyze` selects `src/util/` as the sole Wave 0 `start_here` unit (`bridge: "napi-rs"`, `exports: 4`, `bridgeable: 4`).

### Recommended `napi-rs` Crate Versions & Feature Flags

Compatible with `rustc 1.100.1` (`napi` v3 MSRV is Rust `1.88.0+`, [docs.rs/napi/3.16.3](https://docs.rs/napi/3.16.3/napi/)) and Node `v24.20.0` (Node-API `10`):

```toml
[dependencies]
napi = { version = "3.16.3", default-features = false, features = ["napi4", "serde-json", "dyn-symbols"] }
napi-derive = "3.7.1" # note: napi-derive has independent 3.x minor versioning from napi!

[build-dependencies]
napi-build = "2.7.0"
```

* Feature `napi9` can be enabled if `SyntaxError` creation or `napi_get_module_file_name` is needed (`napi` version features are cumulative; `napi4` + `dyn-symbols` are default).
* When using `rust-anything bridge`, `src/lib.rs`, `src/js.rs`, and `src/utf16.rs` are generated automatically; hand-written migration code goes only in `src/port.rs` (`rust-anything/SKILL.md:131`).

### 3.1 `null`, `undefined`, and Non-String Coercion

By default, `napi-rs` strictly validates JS argument types via `ValidateNapiValue` (`napi_typeof`) and **throws a `TypeError`** instead of performing JavaScript implicit coercion ([napi.rs type conversions](https://napi.rs)). That creates sharp divergences across `src/util/`:

| Export | JS behavior on `null` / `undefined` / `123` / `{toString}` | Naive `#[napi] fn(s: String)` behavior | Required Bridge Strategy |
| :--- | :--- | :--- | :--- |
| `formatSlug(str)` | Throws `TypeError` on `null`/`undefined`/`123`/`{}`; calls `.normalize()` on duck-typed object | Throws `TypeError` on all non-strings (**matches error class**, message differs!) | `String` (or `Option<String>` -> `Err("TypeError: ...")` to match message under `record --messages`). |
| `validateEmail(email)` | Calls `RegExp.prototype.test` -> `ToString(email)`: `null`->`false`, `undefined`->`false`, `123`->`false`, `{toString:()=>"x@y.z"}`->**`true`** | **MISMATCH:** Throws `TypeError` on `null`, `undefined`, `123`, `{toString}`! | Accept `Unknown<'env>` and call `val.coerce_to_string()` (Node-API `napi_coerce_to_string`, [docs.rs/napi](https://docs.rs/napi/3.16.3/napi/bindgen_prelude/struct.Unknown.html)), or coerce in the JS shim. |
| `validatePassword(pw)` | Calls `validRegex.test(pw)` (`ToString`) then `pw.length > 20`: `null`/`undefined`/`123` -> **`false`** (short-circuits before `.length`); `{toString:()=>"A".repeat(25)+"1"}` -> **`true`** (`undefined > 20` is `false`!) | **MISMATCH:** Throws `TypeError` on `null`, `undefined`, `123`, `{toString}`! | Accept `Unknown<'env>`: call `coerce_to_string()` for regex check, AND read `.length` on original object (only if `pw` is a JS string/object with numeric `length`) if full dynamic parity is required. |
| `validateConfirmPassword(a, b)` | `a !== b` (`IsStrictlyEqual`) on **any** JS values: `(null, undefined)`->`false`, `("1", 1)`->`false`, `(NaN, NaN)`->`false`, `(-0, 0)`->`true` | **MISMATCH:** Throws `TypeError` on any non-string argument! | Accept `(Unknown<'env>, Unknown<'env>)` and call `napi_strict_equals` (or in `rust-anything`'s `port.rs`, compare `serde_json::Value` respecting `js::undefined()` = `{"$undefined": true}` and `{"$num": "NaN"}` markers per `typescript.md:14-18`). |

* **Watch out with `Option<T>` in `napi-rs`:**
  * As an **input**, `Option<String>` accepts `string | null | undefined` (`None` for both `null` and `undefined` — loses the distinction between `null` and `undefined`, which breaks `validateConfirmPassword(null, undefined)` where `None == None` would wrongly return `true`!). Use `Either<T, Undefined>` / `Null` / `Unknown` whenever `null` and `undefined` behave differently ([docs.rs/napi/bindgen_prelude](https://docs.rs/napi/3.16.3/napi/bindgen_prelude/index.html)).
  * As an **output**, `Option<T>` maps `None` to JS **`null`** (not `undefined`).
* **Watch out with `coerce_to_string()` on `Symbol`:** In JS, `ToString(Symbol())` throws `TypeError: Cannot convert a Symbol value to a string`; `napi_coerce_to_string` invokes the exact same V8 `ToString` abstract operation (including user `toString`/`Symbol.toPrimitive` hooks and throwing `TypeError` on `Symbol`).

### 3.2 UTF-16 vs UTF-8 & Lone Surrogates

JavaScript strings are **WTF-16** (sequences of 16-bit code units that may contain unpaired surrogates `0xD800..=0xDFFF`); Rust `String` / `&str` are strictly valid **UTF-8** (Unicode scalar values only).

1. **`&str` is output-only in `napi-rs`:** You cannot accept `s: &str` as a `#[napi]` function parameter; inputs must be `String`, `Utf16String`, `JsString`, or `Unknown` ([napi.rs string conversions](https://napi.rs)).
2. **Silent `U+FFFD` replacement in `napi_get_value_string_utf8`:** When `napi-rs` converts a JS string to Rust `String`, Node-API calls V8's `v8::String::WriteUtf8`, which silently replaces every lone surrogate (`\uD800`..`\uDFFF`) with `U+FFFD` (``).
   * **Silent data corruption trap:** `validateConfirmPassword("a\uD800", "a\uD801")` returns **`false`** in JS, but naive `#[napi] fn(a: String, b: String)` receives `("a\u{FFFD}", "a\u{FFFD}")` and returns **`true`**!
   * **Fix:** Use `napi::bindgen_prelude::Utf16String` (`napi_get_value_string_utf16`, [docs.rs/napi `Utf16String`](https://docs.rs/napi/3.16.3/napi/bindgen_prelude/struct.Utf16String.html)) or `napi_strict_equals` when exact WTF-16 code-unit identity matters.
3. **`rust-anything`'s generated lone-surrogate guard (`typescript.md:40-41`):**
   > *"Lone surrogates: a JS string can hold one, a Rust `String` cannot. The generated guard throws a `TypeError` for such an argument instead of altering it; report it as a difference."*
   * Impact on `src/util/`: In Node `v24.20.0`, `formatSlug("A\uD800B")` returns `"ab"` and `validateEmail("a\uD800@b.c")` returns `true`. When bridged through `rust-anything`'s generated wrapper, those lone-surrogate inputs throw `TypeError` and must be documented as an approved difference (via `known-diffs.jsonl` only after user approval, per `SKILL.md:200-203`).
4. **Length & offset units (`typescript.md:19-21`):**
   * `s.len()` in Rust is UTF-8 bytes (`"¥".len() == 2`, `"🎉".len() == 4`); `s.length` in JS is UTF-16 code units (`"¥".length == 1`, `"🎉".length == 2`); `s.chars().count()` is Unicode scalar values (`"¥".chars().count() == 1`, `"🎉".chars().count() == 1`).
   * For `validatePassword` (`validate.js:9`), all allowed characters are BMP (`<= U+FFFF`), so `chars().count() == encode_utf16().count()`; never use `str::len()`.
   * For any future unit returning string slices or UTF-16 offsets, use `rust-anything`'s generated `src/utf16.rs` helpers (`utf16::slice_units` + `js::utf16_string`).

### 3.3 `regex` vs `fancy-regex` vs Hand-Written Predicates

| Pattern Location | Original JS Pattern | `regex = "1.13.2"`? | `fancy-regex = "0.20.2"`? | Recommended Implementation |
| :--- | :--- | :--- | :--- | :--- |
| `src/util/format.js:4` | `/[\u0300-\u036f]/g` | Yes | Overkill | Char range match `'\u{0300}'..='\u{036F}'` in `.nfd()` loop |
| `src/util/format.js:5-6` | `/đ/g`, `/Đ/g` | Yes | Overkill | Match arm `'đ' \| 'Đ' => out.push('d')` in same loop |
| `src/util/format.js:9-10` | `/[^a-z0-9\s-]/g`, `/\s+/g` | Only with explicit 25-char `JS_WS` (NOT `\s` and NOT `(?-u)\s`) | Overkill | Single-pass char loop with `is_js_whitespace(c)` |
| `src/util/format.js:11` | `/-+/g` | Yes | Overkill | Folded into same loop via `prev_hyphen: bool` |
| `src/util/validate.js:2` | `/^[^\s@]+@[^\s@]+\.[^\s@]+$/` | Only with explicit 25-char `JS_WS` | Overkill | `split('@')` + `is_js_whitespace` + interior `'.'` check (zero deps) |
| `src/util/validate.js:8` | 4 lookaheads `(?=...)` + `[![\]¥...]{8,}$` | **NO — compile error** (lookaheads unsupported) | Only after `\d`->`[0-9]` & `[`->`\[`; backtracking engine + `Result` error path | **Hand-written linear loop** (4 booleans + `is_ascii_punctuation() \|\| c == '¥'` + `char_count` in `8..=20`) |
| `src/config/passport.js:15` | `/\/+$/` | Yes | Overkill | `js_trim(s).trim_end_matches('/')` (zero deps) |

**`rust-anything gate` compliance advantage (`SKILL.md:250-256`):**
* `gate` forbids `unwrap()`, `expect()`, and `panic!()` in functions whose original can error, and caps port size at `3x original + 50` LOC (`src/util/` = `44` LOC -> budget `182` LOC).
* Avoiding `regex` and `fancy-regex` in `src/util/` eliminates `Regex::new(...).unwrap()` / `is_match(...)?` failure paths completely, guarantees linear `O(n)` runtime, and keeps `port.rs` well under `100` LOC.

### 3.4 `rust-anything` Recording & `gate` Notes for `src/util/`

* **Arrow-function CJS exports (`typescript.md:54-56`):** `format.js:1` and `validate.js:1,6,15` define `const fn = (...) => ...` exported via `module.exports = { ... }`. Verify during `rust-anything record` that all 4 exports are captured (and because `test_files: 0`, provide domain `--inputs inputs.jsonl` covering Vietnamese diacritics, `đ`/`Đ`/`Ð`, `U+0085`/`U+FEFF`/`U+00A0`, `"🎉 hello 🎉"`, Arabic-Indic digit `١`, 20-char `¥` passwords, and `null`/`undefined`/non-string calls).
* **Error class & message matching (`typescript.md:9-13`):** Return `Err("TypeError: ...".into())` for JS `TypeError` throws (never `panic!`). Under `record --messages`, error message wording is compared as well as error class.

---

## 4. Recommended Crate Summary (Compatible with `rustc 1.100.1`)

| Crate | Recommended Version | Feature Flags | Purpose | Primary Source |
| :--- | :--- | :--- | :--- | :--- |
| `unicode-normalization` | `"0.1.26"` | default (`["std"]`) | NFD decomposition in `formatSlug` (Unicode 17.0 tables) | [docs.rs/unicode-normalization/0.1.26](https://docs.rs/unicode-normalization/0.1.26) |
| `icu_normalizer` *(optional alt)* | `"2.4.0"` | `["compiled_data"]` | ICU4X NFD if broader `Intl` parity is later needed | [docs.rs/icu_normalizer/latest](https://docs.rs/icu_normalizer/latest/icu_normalizer/) |
| `regex` *(optional)* | `"1.13.2"` | default (`std`, `perf`, `unicode`) | Linear-time regex (only with explicit 25-char `JS_WS`; cannot run lookaheads) | [docs.rs/regex/1.13.2](https://docs.rs/regex/1.13.2/regex/) |
| `fancy-regex` *(optional)* | `"0.20.2"` | default (`std`, `perf`, `unicode`) | Only if keeping `validate.js:8` as a literal lookahead regex (after `[0-9]` & `\[` fixes) | [docs.rs/fancy-regex/latest](https://docs.rs/fancy-regex/latest/fancy_regex/) |
| `napi` | `"3.16.3"` | `default-features = false, features = ["napi4", "serde-json", "dyn-symbols"]` | Node-API bridge (MSRV 1.88+; Node-API v10 on Node 24) | [docs.rs/napi/3.16.3](https://docs.rs/napi/3.16.3/napi/) |
| `napi-derive` | `"3.7.1"` | default | `#[napi]` proc macros | [docs.rs/napi-derive/latest](https://docs.rs/napi-derive/latest/napi_derive/) |
| `napi-build` | `"2.7.0"` | default (`[build-dependencies]`) | Link setup for Node-API cdylib | [crates.io/crates/napi-build](https://crates.io/crates/napi-build) |
| `rand` *(Wave 1 lift)* | `"0.10.4"` | default | CSPRNG replacement for `passport.js:44` (post-gate, with user approval) | [docs.rs/rand/0.10.4](https://docs.rs/rand/0.10.4/rand/) |
| `serde` / `serde_json` *(Wave 1 lift)* | `"1"` | `serde`: `["derive"]` | JSON serialization (with custom JS-number serializer for `PostsController`) | [docs.rs/serde_json](https://docs.rs/serde_json/latest/serde_json/) |

---

## 5. Primary Source References

* **Repository & `node_modules/`:**
  * `src/util/format.js:1-14`, `src/util/validate.js:1-26`, `src/util/mongoose.js:1-8`
  * `src/app/controllers/PostsController.js:1-78`, `src/app/controllers/UserController.js:1-122`
  * `src/config/passport.js:1-108`, `src/app/models/Post.js:1-44`
  * `node_modules/express/lib/application.js:97`, `node_modules/express/lib/utils.js:160-179` (`express@5.1.0`)
  * `node_modules/mongoose/lib/document.js:4128-4130` (`mongoose@8.15.2`)
  * `node_modules/mongoose-slug-generator/lib/slug-generator.js:1-117` (`mongoose-slug-generator@1.0.4`)
* **Migration guide:**
  * `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`
  * `C:\Users\HieuLM\.gemini\config\skills\rust-anything\SKILL.md`
* **ECMA-262 & Unicode specifications:**
  * [ECMA-262 `String.prototype.normalize`](https://tc39.es/ecma262/#sec-string.prototype.normalize)
  * [ECMA-262 `String.prototype.toLowerCase`](https://tc39.es/ecma262/#sec-string.prototype.tolowercase)
  * [ECMA-262 `String.prototype.trim`](https://tc39.es/ecma262/#sec-string.prototype.trim), [`WhiteSpace`](https://tc39.es/ecma262/#sec-white-space), [`LineTerminator`](https://tc39.es/ecma262/#sec-line-terminators)
  * [ECMA-262 `CharacterClassEscape`](https://tc39.es/ecma262/#sec-character-class-escape), [`RegExp.prototype.test`](https://tc39.es/ecma262/#sec-regexp.prototype.test)
  * [ECMA-262 `ToIntegerOrInfinity`](https://tc39.es/ecma262/#sec-tointegerorinfinity), [`ToString`](https://tc39.es/ecma262/#sec-tostring), [`IsStrictlyEqual`](https://tc39.es/ecma262/#sec-isstrictlyequal)
  * [ECMA-262 `Array.prototype.slice`](https://tc39.es/ecma262/#sec-array.prototype.slice), [`String.prototype.slice`](https://tc39.es/ecma262/#sec-string.prototype.slice), [`Number.prototype.toString`](https://tc39.es/ecma262/#sec-number.prototype.tostring)
  * [Unicode Character Database `PropList.txt`](https://www.unicode.org/Public/UCD/latest/ucd/PropList.txt) (`White_Space` includes `U+0085`, excludes `U+FEFF`)
* **Rust & Node-API docs:**
  * [Rust `std::primitive::char::is_whitespace`](https://doc.rust-lang.org/std/primitive.char.html#method.is_whitespace), [`str::trim`](https://doc.rust-lang.org/std/primitive.str.html#method.trim), [`str::trim_ascii`](https://doc.rust-lang.org/std/primitive.str.html#method.trim_ascii)
  * [docs.rs/unicode-normalization/0.1.26](https://docs.rs/unicode-normalization/0.1.26), [docs.rs/icu_normalizer/latest](https://docs.rs/icu_normalizer/latest/icu_normalizer/)
  * [docs.rs/regex/1.13.2](https://docs.rs/regex/1.13.2/regex/), [docs.rs/fancy-regex/latest](https://docs.rs/fancy-regex/latest/fancy_regex/)
  * [docs.rs/napi/3.16.3](https://docs.rs/napi/3.16.3/napi/), [docs.rs/napi-derive/latest](https://docs.rs/napi-derive/latest/napi_derive/), [napi.rs](https://napi.rs)
  * [docs.rs/rand/0.10.4](https://docs.rs/rand/0.10.4/rand/), [docs.rs/serde_json](https://docs.rs/serde_json/latest/serde_json/)
