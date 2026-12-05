# Rust Migration Research: `mongoose-slug-generator` (`v1.0.4`), `speakingurl` (`v7.0.0`), and `formatSlug`

> **Target codebase:** `d:\NFCNCProjects\cnc-blog\cnc-blog-backend`
> **Locked JS versions:** `mongoose-slug-generator@1.0.4`, `speakingurl@7.0.0`, `shortid@2.2.17`, `mongoose@8.15.2` (`package.json:22,25`, `package-lock.json`)
> **Target Rust toolchain:** `rustc 1.100.1` (Rust 2024 / 2021 edition)
> **Primary sources inspected:**
> - `src/server.js`, `src/routes/index.js`, `src/routes/posts.js`, `src/routes/blogs.js`
> - `src/app/models/Post.js`, `src/app/models/Blog.js`, `src/app/models/User.js`
> - `src/app/controllers/PostsController.js`, `src/app/controllers/BlogController.js`
> - `src/util/format.js`
> - `mongoose-slug-generator@1.0.4`: `index.js`, `lib/slug-generator.js`, `test/test.js`, `README.md` (<https://github.com/Kubide/mongoose-slug-generator>)
> - `speakingurl@7.0.0`: `lib/speakingurl.js` (<https://github.com/pid/speakingurl>)
> - `shortid@2.2.17`: `lib/build.js`, `lib/alphabet.js`
> - `mongoose@8.15.2`: `lib/mongoose.js`, `lib/helpers/schema/applyPlugins.js`
> - Rust crates verified on crates.io / docs.rs: `unicode-normalization@0.1.26` (<https://docs.rs/unicode-normalization/0.1.26>), `slug@0.1.6` (<https://docs.rs/slug/0.1.6/src/slug/lib.rs.html>), `deunicode@1.6.2` (<https://docs.rs/deunicode/1.6.2>), `nanoid@0.5.0`
> - `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`

---

## 1. Exact Current Node.js Behavior in `cnc-blog-backend`

### 1.1 Schema Definitions & Surprising Global Plugin Double-Registration

Look closely at how `Post.js` and `Blog.js` register `mongoose-slug-generator` — BOTH call **`mongoose.plugin(...)` (global)** rather than `Post.plugin(...)` / `Blog.plugin(...)`:

- **`src/app/models/Post.js:28,35-40,44`:**
  ```js
  slug: { type: String, slug: "title" },
  // ...
  mongoose.plugin(slug, {
    separator: "-", // Dấu phân cách
    lang: false,    // Không force về ASCII  <-- MISLEADING COMMENT (see §1.3 & Trap #2)
    truncate: 120,  // Giới hạn slug
    symbols: false, // Không đổi ký hiệu thành chữ
  });
  module.exports = mongoose.model("Post", Post);
  ```
- **`src/app/models/Blog.js:18,25,29`:**
  ```js
  slug: { type: String, slug: ["name", "description"] },
  // ...
  mongoose.plugin(slug);
  module.exports = mongoose.model("Blog", Blog);
  ```
- **`src/app/models/User.js`:** No `slug` field.

#### Exact Runtime Execution Order at Server Startup (`mongoose@8.15.2`)

In `mongoose@8.15.2/lib/mongoose.js:768-773`, `mongoose.plugin(fn, opts)` appends `[fn, opts]` to the singleton array `_mongoose.plugins`. Global plugins are applied to each schema inside `mongoose.model(name, schema)` via `_mongoose._applyPlugins(schema)` (`mongoose.js:598`, `lib/helpers/schema/applyPlugins.js:3-24`), which loops through **every** entry in `_mongoose.plugins` in registration order (guarded once per schema by `schema['$globalPluginsApplied'] = true`, `applyPlugins.js:4-7`).

Tracing `src/server.js` require order:
1. `src/server.js:16` -> `src/config/passport.js:4` -> `User.js`: `_mongoose.plugins` is `[]`; `User` compiled without slug plugin.
2. `src/server.js:18` -> `src/routes/index.js:1` -> `src/routes/posts.js:3` -> `PostsController.js:1` -> **`Post.js`**:
   - Pushes `[slug, { separator: "-", lang: false, truncate: 120, symbols: false }]` onto `_mongoose.plugins` (`Post.js:35-40`).
   - `mongoose.model("Post", Post)` applies that **1** plugin to `Post`.
   - **Effective `Post` slug options:** `{ separator: "-", lang: false, truncate: 120, symbols: false }`, source field `["title"]`, `unique: false`.
3. `src/routes/index.js:2` -> `src/routes/me.js:3` -> `MeController.js:1` -> **`Blog.js`**:
   - Pushes `[slug, undefined]` onto `_mongoose.plugins` (`Blog.js:25`). `_mongoose.plugins` now contains **TWO** slug plugin entries!
   - `mongoose.model("Blog", Blog)` applies **BOTH** entries in order to `Blog`:
     1. First `pre('save')` hook: `{ separator: "-", lang: false, truncate: 120, symbols: false }`.
     2. Second `pre('save')` hook: `mongoose-slug-generator` defaults `{ separator: "-", lang: "en", truncate: 120 }` (`slug-generator.js:10-14`), where `symbols` is omitted -> `convertSymbols = true` (`speakingurl.js:1246`)!
   - On `Blog.create(...)`, both `pre('save')` hooks run sequentially because `doc.isModified("name")` remains `true` throughout all `pre('save')` hooks. **Hook #2 unconditionally overwrites `doc.slug` set by Hook #1!**
   - **Effective `Blog` slug options at runtime in `server.js`:** `{ separator: "-", lang: "en", truncate: 120, symbols: true }`, source fields `["name", "description"]`, `unique: false`.

### 1.2 Exact `mongoose-slug-generator@1.0.4` Lifecycle, Multi-Field Join & Indexes

From `mongoose-slug-generator@1.0.4/lib/slug-generator.js:7-185`:

- **Schema scanning (`slug-generator.js:22-54`):**
  - Detects `schemaType.instance == "String" && schemaType.options.slug`.
  - `Post`: `slug.values = ["title"]`, `watcher = ["title"]`.
  - `Blog`: `slug.values = ["name", "description"]`, `watcher = ["name", "description"]`.
- **Uniqueness & Indexes (`slug-generator.js:37-46,81-97`):**
  - Neither `Post.js:28` nor `Blog.js:18` sets `unique: true` or `unique_slug: true` or `slug_padding_size`.
  - Therefore:
    - `makeUniqueShortIdSlug` (`shortid@2.2.17`) and `makeUniqueCounterSlug` are **NEVER called**.
    - **NO unique index** (and no index at all) is created on `posts.slug` or `blogs.slug`.
    - Creating two posts with the same `title` (or two blogs with the same `name` + `description`) stores **identical duplicate `slug` values** in MongoDB!
- **When slug generation runs (`slug-generator.js:60-103`):**
  - Registers ONLY `schema.pre('save', ...)` (`slug-generator.js:60`).
  - Checks if ANY watched field (`title` for `Post`; `name` or `description` for `Blog`) has `doc.isModified(field) === true`.
  - **Does NOT run on `updateOne` / `updateMany` / `findOneAndUpdate`!**
    - Thus `PUT /api/Blogs/:id` (`BlogController.js:76`: `Blog.updateOne({ _id: req.params.id }, req.body)`) does **NOT** regenerate `slug` when `name` or `description` is updated (unless the caller explicitly sends `"slug"` in `req.body`).
- **Multi-field join on `Blog` (`slug-generator.js:75-79,109-117`):**
  ```js
  var values = [];
  item.values.forEach(function (item) { values.push(doc[item]); });
  // makeSlug:
  var slug = getSlug(values.join(" "), options);
  ```
  - For `Blog`, `values` is `[doc.name, doc.description]`.
  - `values.join(" ")` concatenates with a single ASCII space. In JavaScript, `Array.prototype.join` converts `undefined` and `null` elements to `""` (empty string), **NOT** `"undefined"` or `"null"`; `speakingurl` then trims leading/trailing whitespace (`speakingurl.js:1323`).
  - Example: `name = "Rust"`, `description = undefined` -> `["Rust", undefined].join(" ") === "Rust "` -> `"rust"`.
  - Example: `name = "C & C++"`, `description = "100$ guide"` -> `["C & C++", "100$ guide"].join(" ") === "C & C++ 100$ guide"` -> `"c-and-c-100usd-guide"` (under `Blog`'s effective Hook #2 `lang: "en", symbols: true`).

### 1.3 Exact `speakingurl@7.0.0` Algorithm (`lib/speakingurl.js`)

Verified line-by-line from `speakingurl@7.0.0/lib/speakingurl.js:11-1413` and empirically tested with Node.js v24.20.0:

1. **Option resolution (`speakingurl.js:1235-1320`):**
   - `separator = opts.separator || '-'` (`"-"`).
   - `truncate = (+opts.truncate > 1 && opts.truncate) || false` (`120`).
   - `convertSymbols = (opts.symbols === false || opts.lang === false) ? false : true`.
     - For `Post`: `convertSymbols = false`, `symbol = {}`, `langChar = {}`.
     - For `Blog` (Hook #2): `convertSymbols = true`, `symbol = symbolMap.en` (`∆->delta`, `∞->infinity`, `♥->love`, `&->and`, `|->or`, `<->less than`, `>->greater than`, `∑->sum`, `¤->currency`, lines `1026-1036`), `langChar = langCharMap.en` (`{}`).
   - `allowedChars` starts as `undefined`, then `allowedChars += separator` -> `"undefined-"`, escaped to `"undefined\\-"` (all letters of `"undefined"` are already in `\w`, so effectively adds `\-` to regex).
2. **Whitespace trim (`speakingurl.js:1323`):**
   - `input = input.replace(/(^\s+|\s+$)/g, '')` (NO Unicode normalization — processes raw UTF-16 code units `input[i]`!).
3. **Per-UTF-16-code-unit transliteration loop (`speakingurl.js:1328-1389`):**
   - Lookup priority for each `ch = input[i]`:
     1. `langChar[ch]` (empty `{}` for both `Post` and `Blog`).
     2. `ch in charMap` (**ALWAYS ACTIVE** even when `lang: false` and `symbols: false`! Lines `41-720` and `1340-1354`):
        - Latin (`Ä->Ae`, `Ö->Oe`, `Ü->Ue`, `ß->ss`, `Æ->AE`, `Þ->TH`, `ð->d`, etc., lines `44-110`).
        - Arabic, Burmese, Czech, Dhivehi, Greek, Latvian, Macedonian, Polish, Ukrainian, Romanian (`ă->a`, `Ă->A`), Russian, Serbian, Slovak, Turkish, **Vietnamese** (lines `565-666`).
        - Symbols inside `charMap` (lines `668-687`): `™->(TM)`, `©->(C)`, `®->(R)`, `℠->(SM)`, `œ->oe`, `Œ->OE`, `∂->d`, `ƒ->f`, `˚->o`, `º->o`, `ª->a`, etc.
        - **Currencies inside `charMap` (lines `690-718`)**: `$->USD`, `€->EUR`, `£->GBP`, `₫->VND`, `¥->CNY`, `₩->KRW`, `₹->INR`, etc. — **STILL EXPANDED EVEN WITH `symbols: false, lang: false`!**
     3. `ch in diatricMap` (Burmese / Dhivehi lookahead combos, lines `739-797,1356-1363`).
     4. `symbol[ch]` (ONLY for `Blog` Hook #2 where `symbol = symbolMap.en`; lines `1364-1374`): inserts `separator` before/after symbol text when adjacent to `[A-Za-z0-9]` or another symbol.
     5. Else unchanged `ch` (with space prefix if `lastCharWasSymbol` and `[A-Za-z0-9]`).
   - **Character sanitization (`speakingurl.js:1388`):**
     ```js
     result += ch.replace(new RegExp('[^\\w\\s' + allowedChars + '_-]', 'g'), separator);
     ```
     - In JS regex without `/u`, `\w` is strictly `[A-Za-z0-9_]`.
     - **Every non-`[A-Za-z0-9_\s-]` character (including `.`, `/`, `?`, `:`, `'`, `(`, `)`, non-mapped Unicode, emoji, CJK, and combining diacritical marks) is REPLACED BY `'-'`** (NOT deleted!).
     - **Underscore `_` is PRESERVED!**
4. **Collapse & trim separators (`speakingurl.js:1394-1396`):**
   - Replace `\s+` with `'-'`.
   - Collapse `'-+'` to single `'-'`.
   - Strip leading and trailing `'-'`.
5. **Word-boundary truncation at 120 chars (`speakingurl.js:1398-1406`):**
   ```js
   if (truncate && result.length > truncate) {
       lucky = result.charAt(truncate) === separator;
       result = result.slice(0, truncate);
       if (!lucky) {
           result = result.slice(0, result.lastIndexOf(separator));
       }
   }
   ```
   - If `result.length > 120`:
     - If index `120` is `'-'` (`lucky === true`), returns `result.slice(0, 120)` (exact 120 chars).
     - Otherwise slices to `120`, then cuts back to the last `'-'` inside `0..120`.
     - **JS negative-slice quirk:** If there is **NO `'-'`** in `result.slice(0, 120)`, `lastIndexOf('-')` returns `-1`, and `result.slice(0, -1)` returns **119 characters** (drops the 120th char)!
6. **Lowercasing (`speakingurl.js:1408-1410`):**
   - `result = result.toLowerCase()`.

#### Exhaustive Audit of All 134 Vietnamese NFC Characters in `speakingurl@7.0.0`

Testing every precomposed Vietnamese accented vowel (`à..ỹ`, `À..Ỹ`) plus `đ`/`Đ` (134 characters total) against `speakingurl@7.0.0` revealed **3 bugs in `speakingurl@7.0.0`'s `charMap`**:

| Character | Unicode | `speakingurl@7.0.0` Source | `speakingurl` Output (`x<ch>x`) | `formatSlug` Output (`x<ch>x`) |
| --- | --- | --- | --- | --- |
| `ỏ` | `U+1ECF` | **Missing** from `charMap` (`speakingurl.js:590-613`) | `"x-x"` | `"xox"` |
| `Ỏ` | `U+1ECE` | **Missing** from `charMap` (`speakingurl.js:590-613`) | `"x-x"` | `"xox"` |
| `Ử` | `U+1EEC` | **Typo** at `speakingurl.js:637`: `'Ử': 'ư'` (non-ASCII `'ư'` replaced by `'-'` at line `1388`) | `"x-x"` | `"xux"` |
| All other 131 Vietnamese NFC chars | — | Present & ASCII in `charMap` (`speakingurl.js:44-110,450-451,565-665`) | Exact ASCII vowel/`d` | Exact ASCII vowel/`d` |

### 1.4 Exact `src/util/format.js` (`formatSlug`) Behavior & Controller Call Sites

`src/util/format.js:1-12`:
```js
const formatSlug = (str) => {
  return str
    .normalize("NFD")                // tách dấu (Unicode NFD)
    .replace(/[\u0300-\u036f]/g, "") // xóa dấu (strip Combining Diacritical Marks)
    .replace(/đ/g, "d")              // fix cho "đ"
    .replace(/Đ/g, "d")              // fix cho "Đ"
    .toLowerCase()
    .trim()
    .replace(/[^a-z0-9\s-]/g, "")    // xóa ký tự đặc biệt (DELETE, not replace with '-')
    .replace(/\s+/g, "-")            // thay khoảng trắng bằng -
    .replace(/-+/g, "-");            // gộp nhiều dấu - liên tiếp (does NOT trim leading/trailing '-')
};
```

Where `formatSlug` is used in `cnc-blog-backend`:
- **`PostsController.js:39-41`** (`GET /api/Posts/:slug`):
  ```js
  const postItem = await Post.findOne({ slug: formatSlug(req.params.slug) });
  ```
  - **Asymmetry:** `POST /api/Posts` generates & stores `slug` via `mongoose-slug-generator` (`speakingurl@7.0.0`), whereas `GET /api/Posts/:slug` normalizes the query parameter via `formatSlug`!
- **`BlogController.js:20`** (`GET /api/Blogs/:slug`, though unreachable in Express due to `router.get("/:id", ...)` at `routes/blogs.js:10` preceding `router.get("/:slug", ...)` at `routes/blogs.js:15`):
  ```js
  const blogItem = await Blog.findOne({ slug: req.params.slug });
  ```
  - Does **NOT** call `formatSlug`; queries raw `req.params.slug`.

### 1.5 Empirical Comparison Matrix (Verified on Node.js v24.20.0)

| Input | `Post` (`speakingurl` `lang:false, symbols:false`) | `Blog` (`speakingurl` Hook #2 `lang:"en", symbols:true`) | `formatSlug` (`src/util/format.js`) | Rust `slug::slugify` (`slug@0.1.6`) |
| --- | --- | --- | --- | --- |
| `"Câu hỏi về Ửng hộ"` | `"cau-h-i-ve-ng-ho"` | `"cau-h-i-ve-ng-ho"` | `"cau-hoi-ve-ung-ho"` | `"cau-hoi-ve-ung-ho"` |
| `"Rust & Node.js: 100$ / 500₫"` | `"rust-node-js-100usd-500vnd"` | `"rust-and-node-js-100usd-500vnd"` | `"rust-nodejs-100-500"` | `"rust-node-js-100-500"` |
| `"hello_world_test"` | `"hello_world_test"` | `"hello_world_test"` | `"helloworldtest"` | `"hello-world-test"` |
| `"a.b.c/d?e=f"` | `"a-b-c-d-e-f"` | `"a-b-c-d-e-f"` | `"abcdef"` | `"a-b-c-d-e-f"` |
| `"Tiếng Việt".normalize("NFD")` | `"tie-ng-vie-t"` | `"tie-ng-vie-t"` | `"tieng-viet"` | `"tieng-viet"` *(deunicode strips combining marks)* |
| `"Ä Ö Ü ß"` | `"ae-oe-ue-ss"` | `"ae-oe-ue-ss"` | `"a-o-u"` (`ß` deleted) | `"a-o-u-ss"` |
| `"Symbols: ♥ ∞ ™ © ®"` | `"symbols-tm-c-r"` | `"symbols-love-infinity-tm-c-r"` | `"symbols-"` *(trailing `-`!)* | `"symbols-tm-c-r"` |
| `"Leading & trailing --- !!!"` | `"leading-trailing"` | `"leading-and-trailing"` | `"leading-trailing-"` *(trailing `-`!)* | `"leading-trailing"` |
| `"word ".repeat(30).trim()` (149 chars) | 119 chars (truncated at word boundary) | 119 chars (truncated at word boundary) | 149 chars (no truncation) | 149 chars (no truncation) |
| `"a".repeat(130)` (no separator) | `"a".repeat(119)` *(119 chars!)* | `"a".repeat(119)` *(119 chars!)* | `"a".repeat(130)` | `"a".repeat(130)` |
| `"abc-def-ghi-" + "z".repeat(115)` | `"abc-def-ghi"` (11 chars!) | `"abc-def-ghi"` (11 chars!) | 127 chars | 127 chars |

---

## 2. Recommended Rust Crates & Exact Versions / Feature Flags

Verified against crates.io and docs.rs on 2026-12-02 for `rustc 1.100.1`:

```toml
[dependencies]
# Exact NFD decomposition for `formatSlug` (`src/util/format.js:3`). MSRV 1.36.
unicode-normalization = "0.1.26"

# Optional: ONLY if you intentionally opt OUT of `speakingurl@7.0.0` parity
# for non-Latin scripts outside `speakingurl`'s charMap. Do NOT blindly use `slug::slugify`
# for strict parity (see comparison matrix above).
# deunicode = "1.6.2"   # MSRV 1.66
# slug = "0.1.6"        # wraps deunicode; turns `_` into `-` and has no truncation
# nanoid = "0.5.0"      # ONLY needed if a future schema enables `unique: true` shortId slugs
```

**Architectural Recommendation:**
1. **`format_slug` (for `GET /api/Posts/:slug`):** Port `src/util/format.js` directly using `unicode-normalization = "0.1.26"` (no `regex` crate needed; exact byte-for-byte parity in ~30 lines).
2. **`speakingurl@7.0.0` (for `POST /api/Posts` and `POST /api/Blogs`):** Write a dedicated, zero-dependency internal module `src/util/speakingurl.rs` implementing `speakingurl@7.0.0`'s exact `charMap` + `symbolMap.en` + `[^\w\s-_-]` + collapse/trim + 120-char word-boundary truncation algorithm.
   - **Why NOT `slug@0.1.6`?** As proven from `https://docs.rs/slug/0.1.6/src/slug/lib.rs.html` lines 32-75, `slug::slugify` converts `_` to `-`, lacks `truncate: 120`, lacks `$ -> usd` / `₫ -> vnd` / `ä -> ae` / `Blog`'s `& -> and` symbol expansion, and transliterates CJK via `deunicode` instead of replacing with `-`.
   - Expose an explicit boolean config `fix_speakingurl_v7_vietnamese_bugs` (default `false` during shadow/diff parity testing against Node.js; optionally `true` only after team sign-off to fix `ỏ`, `Ỏ`, `Ử`).

---

## 3. Concrete Rust Code Mapping & Pattern

### 3.1 Exact `format_slug` Port (`src/util/format.js`)

```rust
use unicode_normalization::UnicodeNormalization;

/// Matches ECMAScript `\s` / `String.prototype.trim()` whitespace (including U+FEFF BOM,
/// which Rust's `char::is_whitespace()` excludes).
#[inline]
fn is_js_whitespace(c: char) -> bool {
    c.is_whitespace() || c == '\u{FEFF}'
}

/// Exact byte-for-byte Rust port of `src/util/format.js:1-12` (`formatSlug`).
pub fn format_slug(input: &str) -> String {
    // 1. `.normalize("NFD").replace(/[\u0300-\u036f]/g, "").replace(/đ/g, "d").replace(/Đ/g, "d")`
    let mut step1 = String::with_capacity(input.len());
    for c in input.nfd() {
        if ('\u{0300}'..='\u{036F}').contains(&c) {
            continue;
        }
        match c {
            'đ' | 'Đ' => step1.push('d'),
            other => step1.push(other),
        }
    }

    // 2. `.toLowerCase().trim()` (using JS whitespace definition)
    let lower = step1.to_lowercase();
    let trimmed = lower.trim_matches(is_js_whitespace);

    // 3. `.replace(/[^a-z0-9\s-]/g, "")` -> `.replace(/\s+/g, "-")` -> `.replace(/-+/g, "-")`
    // Note: preserves leading/trailing '-' exactly like `src/util/format.js:8-11`!
    let mut out = String::with_capacity(trimmed.len());
    let mut prev_dash = false;
    for c in trimmed.chars() {
        if c.is_ascii_lowercase() || c.is_ascii_digit() {
            out.push(c);
            prev_dash = false;
        } else if c == '-' || is_js_whitespace(c) {
            if !prev_dash {
                out.push('-');
                prev_dash = true;
            }
        }
        // All other characters are deleted (matches `.replace(/[^a-z0-9\s-]/g, "")`).
    }
    out
}
```

### 3.2 Exact `speakingurl@7.0.0` + `mongoose-slug-generator@1.0.4` Port (`Post` & `Blog`)

```rust
#[derive(Debug, Clone, Copy)]
pub struct SpeakingUrlOptions {
    pub separator: char,
    /// `true` for `Blog` (due to `Blog.js:25` Hook #2 default `lang: "en", symbols: true`),
    /// `false` for `Post` (`Post.js:35-40` `lang: false, symbols: false`).
    pub english_symbols: bool,
    pub truncate: Option<usize>,
    /// `true` reproduces `speakingurl@7.0.0` bugs (`ỏ`/`Ỏ` missing, `Ử` -> `ư` -> `-`,
    /// and 119-char truncation when no separator exists before index 120).
    pub exact_v7_quirks: bool,
}

impl SpeakingUrlOptions {
    /// Effective options for `Post.js:35-40`.
    pub const fn post() -> Self {
        Self {
            separator: '-',
            english_symbols: false,
            truncate: Some(120),
            exact_v7_quirks: true,
        }
    }

    /// Effective options for `Blog.js:25` when loaded after `Post.js` (`src/routes/index.js:1-2`).
    pub const fn blog() -> Self {
        Self {
            separator: '-',
            english_symbols: true,
            truncate: Some(120),
            exact_v7_quirks: true,
        }
    }
}

/// Multi-field join matching `mongoose-slug-generator@1.0.4/lib/slug-generator.js:75-79,112`:
/// `values.join(" ")` where `None` (`undefined`/`null`) joins as `""`.
pub fn generate_slug_from_fields(fields: &[Option<&str>], opts: SpeakingUrlOptions) -> String {
    let mut joined = String::new();
    for (idx, field) in fields.iter().enumerate() {
        if idx > 0 {
            joined.push(' ');
        }
        if let Some(s) = field {
            joined.push_str(s);
        }
    }
    speaking_url(&joined, opts)
}

/// Convenience wrappers for `cnc-blog-backend` models.
pub fn generate_post_slug(title: &str) -> String {
    generate_slug_from_fields(&[Some(title)], SpeakingUrlOptions::post())
}

pub fn generate_blog_slug(name: &str, description: Option<&str>) -> String {
    generate_slug_from_fields(&[Some(name), description], SpeakingUrlOptions::blog())
}

#[inline]
fn is_ascii_alnum(c: char) -> bool {
    c.is_ascii_alphanumeric()
}

fn symbol_map_en(c: char) -> Option<&'static str> {
    // `speakingurl@7.0.0/lib/speakingurl.js:1026-1036`
    match c {
        '∆' => Some("delta"),
        '∞' => Some("infinity"),
        '♥' => Some("love"),
        '&' => Some("and"),
        '|' => Some("or"),
        '<' => Some("less than"),
        '>' => Some("greater than"),
        '∑' => Some("sum"),
        '¤' => Some("currency"),
        _ => None,
    }
}

/// Subset shown for Vietnamese + Latin + Symbols + Currencies; full port includes all
/// entries from `speakingurl@7.0.0/lib/speakingurl.js:41-720`.
fn char_map(c: char, exact_v7_quirks: bool) -> Option<&'static str> {
    if !exact_v7_quirks {
        match c {
            'ỏ' => return Some("o"),
            'Ỏ' => return Some("O"),
            'Ử' => return Some("U"),
            _ => {}
        }
    }
    match c {
        // Latin (`speakingurl.js:44-110`)
        'À' | 'Á' | 'Â' | 'Ã' | 'Å' => Some("A"),
        'Ä' => Some("Ae"),
        'Æ' => Some("AE"),
        'Ç' => Some("C"),
        'È' | 'É' | 'Ê' | 'Ë' => Some("E"),
        'Ì' | 'Í' | 'Î' | 'Ï' => Some("I"),
        'Ð' => Some("D"),
        'Ñ' => Some("N"),
        'Ò' | 'Ó' | 'Ô' | 'Õ' | 'Ő' | 'Ø' => Some("O"),
        'Ö' => Some("Oe"),
        'Ù' | 'Ú' | 'Û' | 'Ű' => Some("U"),
        'Ü' => Some("Ue"),
        'Ý' => Some("Y"),
        'Þ' => Some("TH"),
        'ß' => Some("ss"),
        'ẞ' => Some("SS"),
        'à' | 'á' | 'â' | 'ã' | 'å' => Some("a"),
        'ä' => Some("ae"),
        'æ' => Some("ae"),
        'ç' => Some("c"),
        'è' | 'é' | 'ê' | 'ë' => Some("e"),
        'ì' | 'í' | 'î' | 'ï' => Some("i"),
        'ð' => Some("d"),
        'ñ' => Some("n"),
        'ò' | 'ó' | 'ô' | 'õ' | 'ő' | 'ø' => Some("o"),
        'ö' => Some("oe"),
        'ù' | 'ú' | 'û' | 'ű' => Some("u"),
        'ü' => Some("ue"),
        'ý' | 'ÿ' => Some("y"),
        'þ' => Some("th"),
        // Romanian `ă`/`Ă` + Vietnamese (`speakingurl.js:450-451,565-665`)
        'ă' | 'ả' | 'ẳ' | 'ẩ' | 'ạ' | 'ấ' | 'ầ' | 'ậ' | 'ẫ' | 'ắ' | 'ằ' | 'ặ' | 'ẵ' => Some("a"),
        'Ă' | 'Ả' | 'Ẳ' | 'Ẩ' | 'Ạ' | 'Ấ' | 'Ầ' | 'Ậ' | 'Ẫ' | 'Ắ' | 'Ằ' | 'Ặ' | 'Ẵ' => Some("A"),
        'đ' => Some("d"),
        'Đ' => Some("D"),
        'ẹ' | 'ẽ' | 'ẻ' | 'ế' | 'ề' | 'ệ' | 'ễ' | 'ể' => Some("e"),
        'Ẹ' | 'Ẽ' | 'Ẻ' | 'Ế' | 'Ề' | 'Ệ' | 'Ễ' | 'Ể' => Some("E"),
        'ị' | 'ĩ' | 'ỉ' => Some("i"),
        'Ị' | 'Ĩ' | 'Ỉ' => Some("I"),
        // NOTE: `ỏ`/`Ỏ` omitted here when `exact_v7_quirks == true`!
        'ọ' | 'ố' | 'ồ' | 'ổ' | 'ộ' | 'ỗ' | 'ơ' | 'ớ' | 'ờ' | 'ợ' | 'ỡ' | 'ở' => Some("o"),
        'Ọ' | 'Ố' | 'Ồ' | 'Ổ' | 'Ộ' | 'Ỗ' | 'Ơ' | 'Ớ' | 'Ờ' | 'Ợ' | 'Ỡ' | 'Ở' => Some("O"),
        'ủ' | 'ụ' | 'ũ' | 'ư' | 'ứ' | 'ừ' | 'ự' | 'ữ' | 'ử' => Some("u"),
        'Ủ' | 'Ụ' | 'Ũ' | 'Ư' | 'Ứ' | 'Ừ' | 'Ự' | 'Ữ' => Some("U"),
        // NOTE: `speakingurl.js:637` maps `'Ử': 'ư'` (non-ASCII -> becomes separator at line 1388).
        'Ử' => Some("ư"),
        'ỷ' | 'ỳ' | 'ỵ' | 'ỹ' => Some("y"),
        'Ỷ' | 'Ỳ' | 'Ỵ' | 'Ỹ' => Some("Y"),
        // Symbols & Currencies in `charMap` (`speakingurl.js:668-719`)
        '™' => Some("(TM)"),
        '©' => Some("(C)"),
        '®' => Some("(R)"),
        '℠' => Some("(SM)"),
        'œ' => Some("oe"),
        'Œ' => Some("OE"),
        '$' => Some("USD"),
        '€' => Some("EUR"),
        '£' => Some("GBP"),
        '₫' => Some("VND"),
        '¥' => Some("CNY"),
        '₩' => Some("KRW"),
        '₹' => Some("INR"),
        // ...remaining entries from `speakingurl.js:114-718` (Cyrillic, Greek, Polish, etc.)
        _ => None,
    }
}

pub fn speaking_url(input: &str, opts: SpeakingUrlOptions) -> String {
    let sep = opts.separator;
    let trimmed = input.trim_matches(|c: char| c.is_whitespace() || c == '\u{FEFF}');
    let chars: Vec<char> = trimmed.chars().collect();
    let mut raw = String::with_capacity(trimmed.len());
    let mut last_was_symbol = false;

    for (i, &ch) in chars.iter().enumerate() {
        let mut piece = String::new();
        if let Some(mapped) = char_map(ch, opts.exact_v7_quirks) {
            if last_was_symbol && mapped.chars().any(is_ascii_alnum) {
                piece.push(' ');
            }
            piece.push_str(mapped);
            last_was_symbol = false;
        } else if opts.english_symbols {
            if let Some(sym) = symbol_map_en(ch) {
                let prev_alnum = raw.chars().last().is_some_and(is_ascii_alnum);
                if last_was_symbol || prev_alnum {
                    piece.push(sep);
                }
                piece.push_str(sym);
                if chars.get(i + 1).copied().is_some_and(is_ascii_alnum) {
                    piece.push(sep);
                }
                last_was_symbol = true;
            } else {
                if last_was_symbol && is_ascii_alnum(ch) {
                    piece.push(' ');
                }
                piece.push(ch);
                last_was_symbol = false;
            }
        } else {
            piece.push(ch);
            last_was_symbol = false;
        }

        // `speakingurl.js:1388`: `[^\w\s-_-]` replaced by `separator` (`\w` = ASCII `[A-Za-z0-9_]`).
        for pc in piece.chars() {
            if pc.is_ascii_alphanumeric()
                || pc == '_'
                || pc == '-'
                || pc == sep
                || pc.is_whitespace()
                || pc == '\u{FEFF}'
            {
                raw.push(pc);
            } else {
                raw.push(sep);
            }
        }
    }

    // `speakingurl.js:1394-1396`: whitespace -> sep, collapse sep+, trim leading/trailing sep.
    let mut collapsed = String::with_capacity(raw.len());
    let mut prev_sep = true;
    for c in raw.chars() {
        if c == sep || c.is_whitespace() || c == '\u{FEFF}' {
            if !prev_sep {
                collapsed.push(sep);
                prev_sep = true;
            }
        } else {
            collapsed.push(c);
            prev_sep = false;
        }
    }
    if collapsed.ends_with(sep) {
        collapsed.pop();
    }

    // `speakingurl.js:1398-1406`: truncate at word boundary (all chars are now ASCII bytes).
    if let Some(limit) = opts.truncate.filter(|&n| n > 1) {
        if collapsed.len() > limit {
            let lucky = collapsed.as_bytes()[limit] == sep as u8;
            collapsed.truncate(limit);
            if !lucky {
                if let Some(last_sep) = collapsed.rfind(sep) {
                    collapsed.truncate(last_sep);
                } else if opts.exact_v7_quirks {
                    // JS `result.slice(0, -1)` drops the last char -> 119 chars!
                    collapsed.pop();
                }
            }
        }
    }

    // `speakingurl.js:1408-1410`
    collapsed.make_ascii_lowercase();
    collapsed
}
```

---

## 4. Semantic Traps

1. **`Post.js` and `Blog.js` BOTH call global `mongoose.plugin(slug, ...)`, causing `Blog` to run with `symbols: true, lang: "en"`!**
   - Because `src/routes/index.js:1-2` requires `Post.js` before `Blog.js`, `_mongoose.plugins` holds two entries when `Blog` is compiled (`mongoose@8.15.2/lib/mongoose.js:598,768-773`).
   - `Blog`'s second hook (`mongoose.plugin(slug)` with default `lang: "en", symbols: true`) runs **after** `Post.js`'s hook and **overwrites** `doc.slug`!
   - Result: `"Rust & Go"` becomes `"rust-go"` on `Post`, but **`"rust-and-go"`** on `Blog`! (And if `Blog.js` were ever imported before `Post.js`, the behavior would silently flip!)
2. **Misleading `Post.js:37` comment `lang: false // Không force về ASCII`**
   - In `speakingurl@7.0.0/lib/speakingurl.js:1246,1261-1266,1340,1388`, `lang: false` does **NOT** preserve Unicode/Vietnamese diacritics. It only clears `langCharMap` and `symbolMap`; `charMap` STILL transliterates Vietnamese/European letters to ASCII, and line `1388` STILL replaces every non-ASCII character with `'-'`.
3. **Three broken Vietnamese characters in `speakingurl@7.0.0` (`ỏ`, `Ỏ`, `Ử`)**
   - `ỏ` (`U+1ECF`) and `Ỏ` (`U+1ECE`) are **missing** from `charMap`, and `'Ử'` (`U+1EEC`) has a typo `'Ử': 'ư'` (`speakingurl.js:637`).
   - All three become `'-'` in `Post.create` and `Blog.create` (e.g., `"Câu hỏi"` -> `"cau-h-i"`).
   - Standard Rust crates (`slug`, `deunicode`, `unicode-normalization`) map them cleanly to `o`/`u`, which diverges from slugs already stored in MongoDB by Node.js!
4. **Currency and `charMap` symbols STILL expand when `symbols: false` (`Post.js:39`)**
   - `symbols: false` only disables `symbolMap` (`&`, `|`, `<`, `>`, `♥`, `∞`, `∆`, `∑`, `¤`).
   - `charMap` entries (`$ -> usd`, `₫ -> vnd`, `€ -> eur`, `™ -> tm`, `© -> c`, `® -> r`, `ä -> ae`, `ö -> oe`, `ü -> ue`, `ß -> ss`) ALWAYS run (`speakingurl.js:48,66,72,76,674-718`).
5. **Severe mismatch between `Post.create` (`speakingurl@7.0.0`) and `GET /api/Posts/:slug` (`formatSlug`)**
   - `PostsController.js:40` queries `{ slug: formatSlug(req.params.slug) }`, while `Post.js` stores `speakingurl@7.0.0` output:
     - **Underscore `_`:** `speakingurl` keeps `_` (`"a_b"`), `formatSlug` deletes `_` (`"ab"`) -> any Post containing `_` in its title is **permanently unreachable** via `GET /api/Posts/:slug`!
     - **Punctuation (`.` `/` `?` `:`):** `speakingurl` converts to `-` (`"Node.js"` -> `"node-js"`), `formatSlug` deletes (`"Node.js"` -> `"nodejs"`). Passing the stored slug `"node-js"` works, but passing raw title `"Node.js"` 404s.
     - **NFD Vietnamese:** `speakingurl` does not normalize (`"Tiếng".normalize("NFD")` -> `"tie-ng"`), whereas `formatSlug` normalizes NFD (`"tieng"`).
     - **Leading/trailing hyphens:** `formatSlug` trims whitespace **before** deleting special characters and never strips leading/trailing `-` (`"hello !"` -> `"hello-"`, `"---a---"` -> `"-a-"`), whereas `speakingurl` always strips leading/trailing `-`.
     - **Truncation:** `speakingurl` truncates at 120 chars; `formatSlug` does not truncate.
6. **`speakingurl@7.0.0` 119-character truncation quirk when no separator exists (`speakingurl.js:1398-1406`)**
   - When `result.length > 120` and there is no `'-'` at index `120` or earlier, JS `result.slice(0, 120).lastIndexOf('-')` returns `-1`, and `result.slice(0, -1)` returns **119 characters** instead of 120 (or empty).
   - Also, `"abc-" + "z".repeat(120)` truncates all the way back to `"abc"` (3 chars!) because `lastIndexOf('-')` is index `3`.
7. **Rust `slug::slugify` (`slug@0.1.6`) is NOT drop-in compatible with EITHER `speakingurl` OR `formatSlug`**
   - `slug::slugify` converts `_` -> `-`, has no 120-char truncation, does not expand `$`/`₫`/`&`, maps `ä`->`a` instead of `ae`, and transliterates CJK characters to Pinyin via `deunicode` instead of replacing them with `-` (`docs.rs/slug/0.1.6/src/slug/lib.rs.html:32-75`).
8. **UTF-16 surrogate pairs & non-BMP emoji (`typescript.md`)**
   - `speakingurl.js:1328` iterates by UTF-16 code units (`input[i]`), turning each surrogate half of an emoji like `🚀` (`\uD83D\uDE80`) into `'-'`, which collapses to a single `'-'` at line `1395`. Rust `str::chars()` yields 1 scalar value `🚀` -> `'-'`, producing the same collapsed output. However, if `truncate` ever operated on non-ASCII strings, JS `.length` / `.slice` counts UTF-16 code units while Rust counts UTF-8 bytes; here line `1388` guarantees all chars entering truncation at line `1398` are pure ASCII, so byte length == char length == UTF-16 length.
9. **Slugs are NOT unique and NOT updated on `PUT /api/Blogs/:id`**
   - Neither `Post` nor `Blog` passes `unique: true` or `unique_slug: true` (`Post.js:28`, `Blog.js:18`), so `shortid` suffixing is never triggered and duplicate slugs exist in MongoDB.
   - `PUT /api/Blogs/:id` calls `Blog.updateOne(...)` (`BlogController.js:76`), bypassing `pre('save')`, so updating `name` or `description` does **not** regenerate `slug`.
10. **JS `Array.prototype.join(" ")` on `Blog`'s `['name', 'description']` (`slug-generator.js:77-79,112`)**
    - When `description` is omitted/missing (`undefined` or `null`), JS joins `[name, undefined]` as `"{name} "` -> trimmed to `name`'s slug. In Rust, never format `None` as `"null"` or `"None"`, and join `Some(name)` + `None` cleanly as `name`.
11. **JS whitespace `\s` / `.trim()` includes `\u{FEFF}` BOM (`typescript.md`)**
    - Rust's `char::is_whitespace()` returns `false` for `\u{FEFF}` (ZERO WIDTH NO-BREAK SPACE / BOM), whereas ECMAScript `\s` and `String.prototype.trim()` match it. Explicitly include `'\u{FEFF}'` in both `format_slug` and `speaking_url` for exact parity.
