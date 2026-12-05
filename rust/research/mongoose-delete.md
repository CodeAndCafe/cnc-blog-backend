# Rust Migration Research: `mongoose-delete` (`v1.0.2`)

> **Target codebase:** `d:\NFCNCProjects\cnc-blog\cnc-blog-backend`
> **Locked JS versions:** `mongoose-delete@1.0.2`, `mongoose@8.15.2`, `mongodb@6.16.0`, `bson@6.10.4` (`package.json:22-23`, `package-lock.json`)
> **Target Rust toolchain:** `rustc 1.100.1` (Rust 2024 / 2021 edition)
> **Primary sources inspected:**
> - `src/app/models/Post.js`, `src/app/models/Blog.js`, `src/app/models/User.js`
> - `src/app/controllers/BlogController.js`, `src/app/controllers/MeController.js`, `src/app/controllers/PostsController.js`, `src/app/controllers/CategoryController.js`
> - `src/routes/blogs.js`, `src/routes/me.js`, `src/routes/posts.js`, `src/routes/category.js`, `src/util/mongoose.js`
> - `mongoose-delete@1.0.2`: `index.js`, `test/index.js`, `README.md` (<https://github.com/dsanel/mongoose-delete>)
> - `mongoose@8.15.2`: `lib/model.js`, `lib/document.js`, `lib/helpers/document/applyDefaults.js`, `lib/helpers/timestamps/setupTimestamps.js`, `lib/helpers/update/applyTimestampsToUpdate.js` (<https://github.com/Automattic/mongoose>)
> - `mongodb@6.16.0`: `lib/operations/update.js`, `lib/operations/delete.js`
> - `mongodb` Rust crate `3.10.2` (<https://docs.rs/mongodb/3.10.2/mongodb/>) and `bson` Rust crate `3.1.0` (<https://docs.rs/bson/3.1.0/bson/>)
> - `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`

---

## 1. Exact Current Node.js Behavior in `cnc-blog-backend`

### 1.1 Plugin Registration & Scope Across Models

| Model | Collection | Plugin Registration | Options | Soft-Delete Active? |
| --- | --- | --- | --- | --- |
| `Post` (`src/app/models/Post.js:42`) | `posts` | `Post.plugin(mongooseDelete, { deletedAt: true, overrideMethods: "all" })` | `deletedAt: true`, `overrideMethods: "all"`, `deletedBy`: unset (`false`), `indexFields`: unset (`false`), `use$neOperator`: unset (defaults to `true`) | **Yes** |
| `Blog` (`src/app/models/Blog.js:27`) | `blogs` | `Blog.plugin(mongooseDelete, { deletedAt: true, overrideMethods: "all" })` | `deletedAt: true`, `overrideMethods: "all"`, `deletedBy`: unset (`false`), `indexFields`: unset (`false`), `use$neOperator`: unset (defaults to `true`) | **Yes** |
| `User` (`src/app/models/User.js:1-63`) | `users` | *None* | N/A | **No** |

### 1.2 Exact MongoDB Document Schema & Field Lifecycle

From `mongoose-delete@1.0.2/index.js:95-115`:

```js
schema.add({ deleted: createSchemaObject(typeKey, Boolean, { default: false, index: indexFields.deleted }) });
if (options.deletedAt === true) {
    schema.add({ deletedAt: createSchemaObject(typeKey, Date, { index: indexFields.deletedAt }) });
}
schema.pre('save', function (next) {
    if (!this.deleted) {
        this.deleted = false;
    }
    next();
});
```

Combined with `{ timestamps: true }` (`Post.js:31`, `Blog.js:21`) and Mongoose's default `versionKey: "__v"`:

1. **Newly created document (`Post.create(...)` / `Blog.create(...)`)**
   - Stored in MongoDB with:
     - `deleted: false` (BSON `Boolean`, written via schema default + `pre('save')` hook at `mongoose-delete@1.0.2/index.js:95,110-115`).
     - `deletedAt`: **absent** (not `null`; no default is defined at `index.js:98`).
     - `deletedBy`: **absent** (`options.deletedBy` is not enabled).
     - `createdAt`: BSON `DateTime` (UTC milliseconds), `updatedAt`: BSON `DateTime`, `__v: 0` (BSON `Int32`).
   - Serialized to HTTP JSON (via `res.json(newBlog)` / `res.json(mongooseToObject(doc))`):
     - `"deleted": false` is present; `"deletedAt"` is **omitted**.
     - `_id` serializes as a 24-char lowercase hex string; `createdAt` and `updatedAt` serialize via JS `Date.prototype.toISOString()` (`YYYY-MM-DDTHH:mm:ss.sssZ`).

2. **Soft-deleted document (`Blog.delete({ _id: req.params.id })`, `BlogController.js:86`)**
   - `mongoose-delete@1.0.2/index.js:83-93,254-278`:
     - Since `mongooseMajorVersion = +'8' = 8 >= 5`, `mainUpdateMethod` is `'updateMany'` and `mainUpdateWithDeletedMethod` is `'updateManyWithDeleted'` (`index.js:83-85`).
     - `Blog.delete(conditions)` constructs `doc = { deleted: true, deletedAt: new Date() }` (`index.js:265-271`) and calls `this.updateManyWithDeleted(conditions, doc, { multi: true }, undefined)` (`index.js:88-89`).
     - Because `updateManyWithDeleted` delegates directly to `Model.updateMany` (`index.js:223-225`), Mongoose's `timestamps` `pre('updateMany')` middleware (`mongoose@8.15.2/lib/helpers/timestamps/setupTimestamps.js:89`, `applyTimestampsToUpdate.js:52-75`) injects `$set.updatedAt = now`, and Mongoose wraps plain top-level fields in `$set`.
   - **Exact MongoDB wire operation:**
     - Collection: `blogs`
     - Command: `updateMany` (does **NOT** filter `deleted: { $ne: true }` because it uses `updateManyWithDeleted`)
     - Filter: `{ _id: ObjectId(req.params.id) }`
     - Update: `{ $set: { deleted: true, deletedAt: ISODate(...), updatedAt: ISODate(...) } }`
   - **Exact HTTP JSON response (`BlogController.js:88`):**
     Returns the raw `mongodb@6.16.0` `UpdateResult` (`mongodb@6.16.0/lib/operations/update.js:102-108`):
     ```json
     {
       "acknowledged": true,
       "modifiedCount": 1,
       "upsertedId": null,
       "upsertedCount": 0,
       "matchedCount": 1
     }
     ```

3. **Restored document (`Blog.restore({ _id: req.params.id })`, `BlogController.js:96`)**
   - `mongoose-delete@1.0.2/index.js:305-320`:
     ```js
     var doc = {
         $unset: {
             deleted: true,
             deletedAt: true,
             deletedBy: true
         }
     };
     return updateDocumentsByQuery(this, conditions, doc, callback);
     ```
   - Calls `Blog.updateManyWithDeleted({ _id: ObjectId(req.params.id) }, { $unset: { deleted: true, deletedAt: true, deletedBy: true } }, { multi: true })`.
   - Mongoose's `timestamps` `pre('updateMany')` middleware (`setupTimestamps.js:89`, `applyTimestampsToUpdate.js:52-75`) ALSO injects `$set: { updatedAt: now }`.
   - **Exact MongoDB wire operation:**
     - Filter: `{ _id: ObjectId(req.params.id) }` (no `deleted` filter)
     - Update: `{ $unset: { deleted: true, deletedAt: true, deletedBy: true }, $set: { updatedAt: ISODate(...) } }`
   - **Resulting MongoDB document on disk:**
     - **`deleted` field is REMOVED (absent), NOT set to `false`!**
     - **`deletedAt` field is REMOVED (absent).**
     - `updatedAt` is updated to current UTC time.
   - **Contrast with instance method `doc.restore()` (`mongoose-delete@1.0.2/index.js:293-303`):**
     - Instance `doc.restore()` sets `this.deleted = false; this.deletedAt = undefined; this.deletedBy = undefined; return this.save();` (never called in `cnc-blog-backend`).
     - Static `Model.restore(...)` (called by `BlogController.js:96`) uses `$unset` instead!
   - **Reading a restored document back via Mongoose:**
     - When `Blog.find()` / `Blog.findById()` hydrates a document whose `deleted` field is absent in MongoDB, Mongoose's `Document` constructor runs `applyDefaults(..., /*isBeforeSetters=*/true)` (`mongoose@8.15.2/lib/document.js:167-171`, `lib/helpers/document/applyDefaults.js:53-115`), filling `doc.deleted = false` in memory before copying BSON fields in `$__init` (`document.js:707`). Thus `mongooseToObject(blog)` emits `"deleted": false` in JSON even though `deleted` is missing on disk.
   - **Exact HTTP JSON response (`BlogController.js:98`):** Raw `UpdateResult` JSON (same 5 camelCase fields as `delete`).

4. **Force-deleted document (`Blog.deleteOne({ _id: req.params.id })`, `BlogController.js:106`)**
   - `deleteOne` is **NOT** in `mongoose-delete`'s `overridableMethods` (`index.js:119`).
   - Permanently removes matching active **or** soft-deleted document from `blogs`.
   - **Exact HTTP JSON response (`BlogController.js:108`):** Raw `mongodb@6.16.0` `DeleteResult` (`mongodb@6.16.0/lib/operations/delete.js:65-68`):
     ```json
     {
       "acknowledged": true,
       "deletedCount": 1
     }
     ```

### 1.3 Exact Indexes Created by `mongoose-delete`

From `mongoose-delete@1.0.2/index.js:45-71,95-103`:
- Neither `Post.js:42` nor `Blog.js:27` passes `indexFields`.
- `parseIndexFields({ deletedAt: true, overrideMethods: "all" })` returns `{ deleted: false, deletedAt: false, deletedBy: false }`.
- **Result:** `mongoose-delete` creates **zero indexes** on `posts` or `blogs`. (Adding a non-unique `{ deleted: 1 }` index in Rust is optional for query performance and does not alter wire/data semantics, but is not created by Node.js.)

### 1.4 Exact Query Filter Overrides & Every Controller Call Site

With `overrideMethods: "all"` and default `use$neOperator = true` (`mongoose-delete@1.0.2/index.js:105-229`):

- **Overridden static methods (9 methods, `index.js:119`):**
  1. Query-builder methods (`index.js:157-180`): `count`, `countDocuments`, `find`, `findOne`
     - Default method appends `.where('deleted').ne(true)` -> MongoDB filter merges `deleted: { $ne: true }` (unless `options.withDeleted === true`, `index.js:162`).
     - `<method>Deleted` appends `.where('deleted').ne(false)` -> MongoDB filter merges `deleted: { $ne: false }`.
     - `<method>WithDeleted` delegates directly to `Model[method]` -> no `deleted` filter added.
  2. Update methods (`index.js:199-225`): `findOneAndUpdate`, `update`, `updateOne`, `updateMany`
     - Default method mutates `args[0].deleted = { '$ne': true }`.
     - `<method>Deleted` mutates `args[0].deleted = { '$ne': false }`.
     - `<method>WithDeleted` delegates directly to `Model[method]`.
  3. `aggregate` (`index.js:138-154,182-197`):
     - `pre('aggregate')` hook unshifts `{ $match: { deleted: { $ne: true } } }` unless `pipeline[0].$match?.deleted?.$ne === false` or `showAllDocuments === 'true'`.
- **Indirectly overridden via Mongoose delegation:**
  - `Model.findById(id)` calls `this.findOne({ _id: id }, ...)` (`mongoose@8.15.2/lib/model.js:2103-2114`) -> **automatically injects `deleted: { $ne: true }`**.
  - `Model.findByIdAndUpdate(id, update, opts)` calls `this.findOneAndUpdate({ _id: id }, ...)` (`mongoose@8.15.2/lib/model.js:2458-2470`) -> **automatically injects `deleted: { $ne: true }`**.
- **NOT overridden by `mongoose-delete`:**
  - `Model.distinct` (`mongoose@8.15.2/lib/model.js:2238-2250`) constructs a raw `Query` without calling `find`/`findOne` -> **does NOT filter out soft-deleted documents!**
  - `Model.deleteOne`, `Model.deleteMany`, `Model.findOneAndDelete`, `Model.findByIdAndDelete`, `Model.estimatedDocumentCount`, `Model.exists` -> **NOT overridden**.

#### Complete Controller Audit in `cnc-blog-backend`

| Route | Controller Call | Effective MongoDB Filter | Soft-Deleted Docs Included? |
| --- | --- | --- | --- |
| `GET /api/Blogs` | `Blog.find()` (`BlogController.js:10`) | `{ deleted: { $ne: true } }` | Excluded |
| `GET /api/Blogs/:slug` *(note: shadowed by `/:id` at `routes/blogs.js:10,15`)* | `Blog.findOne({ slug })` (`BlogController.js:20`) | `{ slug, deleted: { $ne: true } }` | Excluded |
| `GET /api/Blogs/:id` | `Blog.findById(id)` (`BlogController.js:55`) | `{ _id: ObjectId(id), deleted: { $ne: true } }` | Excluded (returns 404 if soft-deleted) |
| `PUT /api/Blogs/:id` | `Blog.updateOne({ _id: id }, req.body)` (`BlogController.js:76`) | `{ _id: ObjectId(id), deleted: { $ne: true } }` | Excluded (`matchedCount: 0` if soft-deleted) |
| `DELETE /api/Blogs/:id` | `Blog.delete({ _id: id })` (`BlogController.js:86`) | `{ _id: ObjectId(id) }` (`updateManyWithDeleted`) | Matches both active & already-deleted |
| `PATCH /api/Blogs/:id/restore` | `Blog.restore({ _id: id })` (`BlogController.js:96`) | `{ _id: ObjectId(id) }` (`updateManyWithDeleted`) | Matches both deleted & active |
| `DELETE /api/Blogs/:id/force` | `Blog.deleteOne({ _id: id })` (`BlogController.js:106`) | `{ _id: ObjectId(id) }` | Deletes active or soft-deleted permanently |
| `GET /api/Me/stored/blogs` | `Blog.find({})` (`MeController.js:8`) | `{ deleted: { $ne: true } }` | Excluded |
| `GET /api/Me/stored/blogs` | `Blog.countDocumentsWithDeleted({ deleted: true })` (`MeController.js:9-11`) | `{ deleted: true }` | **Only** soft-deleted (`deleted === true`) |
| `GET /api/Me/trash/blogs` | `Blog.findWithDeleted({ deleted: true })` (`MeController.js:23`) | `{ deleted: true }` | **Only** soft-deleted (`deleted === true`) |
| `GET /api/Posts` | `Post.find().sort({ createdAt: -1 })` (`PostsController.js:10`) | `{ deleted: { $ne: true } }` | Excluded |
| `GET /api/Posts/:slug` | `Post.findOne({ slug: formatSlug(slug) })` (`PostsController.js:39-41`) | `{ slug: formatSlug(slug), deleted: { $ne: true } }` | Excluded |
| `GET /api/Categories/:slug` | `Post.distinct("categories", { categories: { $regex: slug, $options: "i" } })` (`CategoryController.js:8`) | `{ categories: { $regex: slug, $options: "i" } }` | **INCLUDED (quirk: `distinct` not overridden!)** |
| `GET /api/Categories/:slug` | `Post.find().select("title categories -_id")` (`CategoryController.js:9`, console-logged only) | `{ deleted: { $ne: true } }` | Excluded |

---

## 2. Recommended Rust Crates & Exact Versions / Feature Flags

Verified against crates.io and docs.rs on 2026-12-02 for compatibility with `rustc 1.100.1` (Rust 2024 or 2021 edition):

```toml
[dependencies]
# Official MongoDB Rust driver (MSRV 1.88).
# Disable default features because `default` enables `compat-3-0-0` -> `bson-2`.
# Enabling `bson-3` cleanly selects `bson` 3.x (re-exported as `mongodb::bson`).
mongodb = { version = "3.10.2", default-features = false, features = ["compat-3-3-0", "bson-3", "rustls-tls", "dns-resolver"] }
# Unified with mongodb's `bson-3` dependency via Cargo feature unification (MSRV 1.81).
bson = { version = "3.1.0", features = ["serde", "chrono-0_4"] }
serde = { version = "1.0.229", features = ["derive"] }
chrono = { version = "0.4.45", features = ["clock"] }
```

- **Why no third-party soft-delete crate?** There is no official MongoDB Rust ORM/plugin layer matching `mongoose-delete`. Implementing soft-delete as a small, typed repository wrapper over `mongodb::Collection<T>` gives 100% control over exact MongoDB wire filters, `$unset` restore semantics, `updatedAt` timestamps, and JSON response DTOs.
- **Note on `mongodb` feature flags** (verified from `https://docs.rs/mongodb/3.10.2/src/mongodb/lib.rs.html` lines 66-74 and crates.io metadata): `mongodb 3.10.2` defaults to `["compat-3-0-0", "rustls-tls", "dns-resolver"]`, where `compat-3-0-0` pulls `bson-2`. Using `default-features = false` with `["compat-3-3-0", "bson-3", "rustls-tls", "dns-resolver"]` avoids linking both `bson 2.x` and `bson 3.x` simultaneously.

---

## 3. Concrete Rust Code Mapping & Pattern

### 3.1 Persistence Structs (DB Layer) vs HTTP DTOs

Keep MongoDB persistence structs (`bson::oid::ObjectId`, `bson::DateTime`) separate from HTTP JSON DTOs (or use custom serialization) so BSON writes native BSON types (`ObjectId`, `DateTime` `0x09`) while HTTP JSON matches Mongoose (`"65f..."` hex strings and `"2026-12-02T16:59:26.123Z"` ISO-8601 millisecond strings):

```rust
use bson::{DateTime as BsonDateTime, Document, doc, oid::ObjectId};
use chrono::SecondsFormat;
use mongodb::{Collection, error::Result as MongoResult, results};
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct BlogDoc {
    #[serde(rename = "_id")]
    pub id: ObjectId,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub user_id: Option<i64>,
    #[serde(rename = "blogId")]
    pub blog_id: i64,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub image: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub level: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub slug: Option<String>,

    // CRITICAL: `#[serde(default)]` handles restored docs where `Blog.restore`
    // executed `$unset: { deleted: true }`, matching Mongoose `applyDefaults` -> `false`.
    #[serde(default)]
    pub deleted: bool,

    // CRITICAL: omit when None so newly created / restored docs do NOT store `deletedAt: null`.
    #[serde(rename = "deletedAt", skip_serializing_if = "Option::is_none")]
    pub deleted_at: Option<BsonDateTime>,

    #[serde(rename = "createdAt")]
    pub created_at: BsonDateTime,
    #[serde(rename = "updatedAt")]
    pub updated_at: BsonDateTime,
    #[serde(rename = "__v", default)]
    pub v: i32,
}

/// Format BSON DateTime identically to JS `Date.prototype.toISOString()` (always 3 ms digits + 'Z').
pub fn format_js_iso_date(dt: BsonDateTime) -> String {
    dt.to_chrono().to_rfc3339_opts(SecondsFormat::Millis, true)
}
```

### 3.2 Soft-Delete Filter & Repository Operations

```rust
/// Injects `deleted: { $ne: true }` to match `mongoose-delete` default (`use$neOperator: true`).
/// Matches BOTH `{ deleted: false }` and documents where `deleted` is absent (restored/legacy).
pub fn active_filter(mut filter: Document) -> Document {
    filter.insert("deleted", doc! { "$ne": true });
    filter
}

/// Exact filter used by `MeController` (`countDocumentsWithDeleted` / `findWithDeleted`).
pub fn deleted_only_filter(mut filter: Document) -> Document {
    filter.insert("deleted", true);
    filter
}

/// Wire-compatible JSON DTO for `mongodb@6.16.0` `UpdateResult`
/// (returned directly by `PUT /api/Blogs/:id`, `DELETE /api/Blogs/:id`, `PATCH /api/Blogs/:id/restore`).
#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct MongooseUpdateResultDto {
    pub acknowledged: bool,
    pub modified_count: u64,
    pub upserted_id: Option<String>,
    pub upserted_count: u64,
    pub matched_count: u64,
}

impl From<results::UpdateResult> for MongooseUpdateResultDto {
    fn from(r: results::UpdateResult) -> Self {
        let upserted_count = u64::from(r.upserted_id.is_some());
        let upserted_id = r.upserted_id.map(|b| match b {
            bson::Bson::ObjectId(oid) => oid.to_hex(),
            other => other.to_string(),
        });
        Self {
            acknowledged: true,
            modified_count: r.modified_count,
            upserted_id,
            upserted_count,
            matched_count: r.matched_count,
        }
    }
}

/// Wire-compatible JSON DTO for `mongodb@6.16.0` `DeleteResult`
/// (returned directly by `DELETE /api/Blogs/:id/force`).
#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct MongooseDeleteResultDto {
    pub acknowledged: bool,
    pub deleted_count: u64,
}

impl From<results::DeleteResult> for MongooseDeleteResultDto {
    fn from(r: results::DeleteResult) -> Self {
        Self {
            acknowledged: true,
            deleted_count: r.deleted_count,
        }
    }
}

/// Matches `Blog.delete({ _id })` (`mongoose-delete@1.0.2/index.js:254-278` + Mongoose timestamps).
/// Uses `update_many` WITHOUT `deleted: { $ne: true }` filter (matching `updateManyWithDeleted`).
pub async fn soft_delete_by_id<T: Send + Sync>(
    coll: &Collection<T>,
    id: ObjectId,
) -> MongoResult<results::UpdateResult> {
    let now = BsonDateTime::now();
    coll.update_many(
        doc! { "_id": id },
        doc! {
            "$set": {
                "deleted": true,
                "deletedAt": now,
                "updatedAt": now,
            }
        },
    )
    .await
}

/// Matches `Blog.restore({ _id })` (`mongoose-delete@1.0.2/index.js:305-320` + Mongoose timestamps).
/// CRITICAL: Uses `$unset` (NOT `$set: { deleted: false }`) to match static `Model.restore`.
pub async fn restore_by_id<T: Send + Sync>(
    coll: &Collection<T>,
    id: ObjectId,
) -> MongoResult<results::UpdateResult> {
    let now = BsonDateTime::now();
    coll.update_many(
        doc! { "_id": id },
        doc! {
            "$unset": {
                "deleted": true,
                "deletedAt": true,
                "deletedBy": true,
            },
            "$set": {
                "updatedAt": now,
            }
        },
    )
    .await
}

/// Matches `Blog.updateOne({ _id }, req.body)` (`BlogController.js:76` + `mongoose-delete` override).
/// Filters `deleted: { $ne: true }` so soft-deleted docs cannot be updated.
pub async fn update_active_by_id<T: Send + Sync>(
    coll: &Collection<T>,
    id: ObjectId,
    mut set_fields: Document,
) -> MongoResult<results::UpdateResult> {
    set_fields.insert("updatedAt", BsonDateTime::now());
    coll.update_one(
        active_filter(doc! { "_id": id }),
        doc! { "$set": set_fields },
    )
    .await
}

/// Matches `Blog.deleteOne({ _id })` (`BlogController.js:106` — permanent force delete).
pub async fn force_delete_by_id<T: Send + Sync>(
    coll: &Collection<T>,
    id: ObjectId,
) -> MongoResult<results::DeleteResult> {
    coll.delete_one(doc! { "_id": id }).await
}
```

---

## 4. Semantic Traps

1. **Static `Blog.restore(...)` uses `$unset`, NOT `deleted: false` (`mongoose-delete@1.0.2/index.js:305-320`)**
   - A naive Rust port that filters active documents with `{ "deleted": false }` will **silently hide every restored document** (whether restored by Node.js or by a `$unset`-faithful Rust port) because MongoDB's `{ deleted: false }` does **not** match documents where `deleted` is absent.
   - Always filter active documents with `{ "deleted": { "$ne": true } }`.
2. **Deserialization crash on missing `deleted` field in restored documents**
   - Because static `Blog.restore` `$unset`s `deleted`, existing MongoDB documents in `blogs` may lack the `deleted` key altogether.
   - In Rust, `pub deleted: bool` **without `#[serde(default)]`** fails with `BsonDeserialization("missing field 'deleted'")` on any restored document. Adding `#[serde(default)]` also restores exact Mongoose `applyDefaults` (`mongoose@8.15.2/lib/document.js:167-171`) JSON parity (`"deleted": false`).
3. **`findDeleted()` vs `findWithDeleted({ deleted: true })` trap (`mongoose-delete@1.0.2/index.js:171-177`, `MeController.js:9-11,23`)**
   - `mongoose-delete`'s built-in `findDeleted()` uses `{ deleted: { $ne: false } }`, which would erroneously include restored documents (where `deleted` is absent)!
   - `MeController.js` avoids `findDeleted()` and instead uses `countDocumentsWithDeleted({ deleted: true })` and `findWithDeleted({ deleted: true })`. Rust trash queries **must** filter strictly on `{ "deleted": true }`, never `{ "deleted": { "$ne": false } }`.
4. **`deletedAt` absence vs `null`**
   - Newly created and restored documents have **no** `deletedAt` field in MongoDB or JSON (`mongoose-delete@1.0.2/index.js:98`).
   - In Rust, `Option<BsonDateTime>` without `#[serde(skip_serializing_if = "Option::is_none")]` writes `"deletedAt": null` into MongoDB and JSON responses, breaking wire parity with `cnc-blog-backend`.
5. **`Post.distinct("categories", ...)` in `CategoryController.js:8` is NOT filtered by `mongoose-delete`**
   - `distinct` is absent from `overridableMethods` (`mongoose-delete@1.0.2/index.js:119`) and `Model.distinct` (`mongoose@8.15.2/lib/model.js:2238-2250`) does not delegate to `find`.
   - Thus `GET /api/Categories/:slug` returns categories from **soft-deleted posts too**, while `GET /api/Posts` excludes them. Decide explicitly whether to preserve exact Node.js quirk parity (omit `deleted: { $ne: true }` in `distinct`) or intentionally fix it.
6. **`Blog.delete` and `Blog.restore` mutate `updatedAt` and match already-deleted/already-active docs**
   - Both run via `updateManyWithDeleted` without any `deleted` predicate (`mongoose-delete@1.0.2/index.js:87-93,277,319`), and Mongoose's `timestamps` `pre('updateMany')` hook (`setupTimestamps.js:89`) injects `$set: { updatedAt: now }`.
   - Re-deleting an already-deleted blog returns `matchedCount: 1, modifiedCount: 1` and overwrites `deletedAt` and `updatedAt`. Re-restoring an active blog also returns `matchedCount: 1, modifiedCount: 1` (due to `updatedAt` changing).
7. **Raw `UpdateResult` / `DeleteResult` JSON wire contract (`BlogController.js:78,88,98,108`)**
   - `mongodb@3.10.2`'s `UpdateResult` (`matched_count`, `modified_count`, `upserted_id`) omits `acknowledged` and `upsertedCount` and uses `snake_case`. Returning it directly breaks clients expecting `mongodb@6.16.0`'s camelCase 5-field `UpdateResult` / 2-field `DeleteResult` (`mongodb@6.16.0/lib/operations/update.js:102-108`, `delete.js:65-68`).
8. **`bson::DateTime` and `ObjectId` serialize as MongoDB Extended JSON under `serde_json` (`docs.rs/bson/3.1.0/bson/struct.DateTime.html`)**
   - Passing a BSON persistence struct directly to `serde_json` emits `{"$date":{"$numberLong":"..."}}` and `{"$oid":"..."}` instead of ISO-8601 strings (`YYYY-MM-DDTHH:mm:ss.sssZ`) and 24-hex strings.
   - Conversely, putting plain `chrono::DateTime<Utc>` directly in a BSON persistence struct stores a BSON **String** instead of BSON **DateTime (`0x09`)**, breaking date range queries and sort/interoperability with Node.js.
9. **`Blog.findById` IS filtered, while `Blog.deleteOne` is NOT**
   - `GET /api/Blogs/:id` (`BlogController.js:55`) delegates to `findOne` (`mongoose@8.15.2/lib/model.js:2113`) and returns `404` for soft-deleted blogs.
   - `PUT /api/Blogs/:id` (`BlogController.js:76`) uses overridden `updateOne` (`deleted: { $ne: true }`) and returns `{ matchedCount: 0, modifiedCount: 0 }` for soft-deleted blogs.
   - `DELETE /api/Blogs/:id/force` (`BlogController.js:106`) uses non-overridden `deleteOne` and deletes from both active and trash states.
10. **Invalid ObjectId strings in `:id` route params**
    - Mongoose throws a `CastError` when `{ _id: req.params.id }` cannot be cast to `ObjectId`, forwarded to `errorHandle.js` (`500`). In Rust, `ObjectId::parse_str` returns `Err(...)` before hitting MongoDB; ensure error status mapping matches the API contract (and note `routes/blogs.js:10` vs `:15` where `GET /:id` shadows `GET /:slug` in Express).
