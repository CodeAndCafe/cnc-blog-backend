# Migrating Mongoose 8.15.2 → Official Rust `mongodb` (v3.x) + `bson` (plus `bcrypt` & `jsonwebtoken`)

Primary-source migration research for `d:\NFCNCProjects\cnc-blog\cnc-blog-backend`, verified against the repository source files, installed `node_modules/` implementations, `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`, and official crate documentation (`docs.rs` / GitHub).

Target Rust toolchain verified locally: **`rustc 1.100.1`** (`cargo 1.100.1`), compatible with **Rust 2024** or **Rust 2021** edition.

---

## 1. Installed Node.js Stack & Exact Current Behavior

Verified from `cnc-blog-backend/node_modules/*/package.json`:

| npm Package | Exact Installed Version | Role in `cnc-blog-backend` |
|---|---|---|
| `mongoose` | `8.15.2` | ODM, schemas, validation, timestamps, `__v`, casting |
| `mongodb` | `6.16.0` | Underlying Node driver (`UpdateResult`, `DeleteResult`, `distinct`) |
| `bson` | `6.10.4` | `ObjectId` generation, hex parsing, `toJSON()` |
| `mongoose-delete` | `1.0.2` | Soft-delete (`deleted`, `deletedAt`, query overrides) on `Blog` & `Post` |
| `mongoose-sequence` | `6.0.1` | Auto-increment numeric IDs via `counters` collection |
| `mongoose-slug-generator` | `1.0.4` | Pre-save slug generation (`speakingurl`) on `Blog` & `Post` |
| `bcrypt` | `6.0.0` | Native C++ OpenBSD bcrypt (`$2b$10$`) password hashing & verification |
| `jsonwebtoken` | `9.0.2` (with `ms@2.1.3`) | HS256 JWT signing (`expiresIn: "30d"`) & verification |

### 1.1 Database Connection (`src/config/db/index.js`)

- `src/config/db/index.js:4-11`:
  - Reads `process.env.MONGO_URI || 'mongodb://localhost:27017/blog_express'` (note `.env.example:4` uses `mongodb://localhost:27017/cnc_blog`).
  - Calls `await mongoose.connect(dbUri)`. On connection failure, logs the error and calls `process.exit(1)`.
  - `src/server.js:52` invokes `db.connect()` **without `await`** before `app.listen(...)`. Mongoose internally buffers commands until connected (`bufferCommands: true` default), while still exiting the process if initial connection fails.

### 1.2 Collections, Schemas, Indexes & Plugins

Mongoose pluralizes model names via `mongoose.pluralize()` (`node_modules/mongoose/lib/mongoose.js:662-663`), verified in Node:

| Model File | Collection Name | Version Key | Timestamps | Auto-Increment Field (`counters.id`) | Soft Delete (`mongoose-delete`) | Slug Field |
|---|---|---|---|---|---|---|
| `src/app/models/Blog.js:29` | `blogs` | `__v` | `createdAt`, `updatedAt` | `blogId` (`Blog.js:26`) | Yes (`deleted`, `deletedAt`, `overrideMethods: "all"`, `Blog.js:27`) | `slug` from `["name", "description"]` (`Blog.js:18`) |
| `src/app/models/Post.js:44` | `posts` | `__v` | `createdAt`, `updatedAt` | `post_id` (`Post.js:41`) | Yes (`deleted`, `deletedAt`, `overrideMethods: "all"`, `Post.js:42`) | `slug` from `"title"` (`Post.js:28`) |
| `src/app/models/User.js:63` | `users` | `__v` | `createdAt`, `updatedAt` | `id` (`User.js:61`) | No | No |
| `node_modules/mongoose-sequence/lib/sequence.js:47,184-210` | `counters` | Disabled (`versionKey: false`) | None | N/A | No | No |

Schema field & index details verified by inspecting compiled `Schema.paths` and `Schema.indexes()`:

1. **`Blog` (`src/app/models/Blog.js:6-28`)**:
   - Fields: `_id: ObjectId`, `user_id: Number`, `blogId: Number`, `name: String` (`maxLength: 255`, **`required: true`**), `description: String`, `image: String`, `level: String`, `slug: String`, `deleted: Boolean` (default `false`), `deletedAt: Date` (unset until soft-deleted), `createdAt: Date`, `updatedAt: Date`, `__v: Number` (`0`).
   - **Existing schema typo**: `Blog.js:10` writes `require: true` (missing `d`) on `user_id`, which Mongoose silently ignores (`Blog.schema.paths.user_id.isRequired === undefined`).
2. **`Post` (`src/app/models/Post.js:6-43`)**:
   - Fields: `_id: ObjectId`, `user_id: Number`, `post_id: Number`, `title: String`, `content: String` (`required`), `description: String` (`required`), `image: String` (`required`), `categories: [String]` (`required`), `slug: String`, `deleted: Boolean` (default `false`), `deletedAt: Date`, `createdAt: Date`, `updatedAt: Date`, `__v: Number` (`0`).
   - **Existing schema typos**: `Post.js:10` (`user_id`) and `Post.js:14` (`title`) write `require:` instead of `required:`; Mongoose only enforces `required` on `content`, `description`, `image`, `categories` (though `PostsController.js:53` manually validates `!title`).
3. **`User` (`src/app/models/User.js:4-62`)**:
   - Fields: `_id: ObjectId`, `id: Number`, `username: String` (`maxLength: 255`, `required`), `email: String` (`maxLength: 255`, `required`, `unique: true`), `password: String` (`maxLength: 255`, optional for SSO), `fullName: String` (`maxLength: 255`, `required`), `dateOfBirth: String` (`maxLength: 255`), `avatarImageUrl: String` (`maxLength: 255`), `authProvider: String` (enum `['local', 'authentik', 'google', 'github', null]`, default `'local'`), `authProviderId: String` (`maxLength: 255`), `isSSOUser: Boolean` (default `false`), `createdAt: Date`, `updatedAt: Date`, `__v: Number` (`0`).
   - Indexes (`User.js:16,59`): `{ email: 1 }` (`unique: true`) and `{ authProvider: 1, authProviderId: 1 }` (`sparse: true`).
4. **`counters` (`node_modules/mongoose-sequence/lib/sequence.js:40-78,184-210,362-431`)**:
   - Schema: `{ id: String, reference_value: Mixed, seq: Number }` with unique index `{ id: 1, reference_value: 1 }`.
   - Because `reference_fields` is omitted on all three models, `reference_value` is always BSON `null` (`sequence.js:145-146`), `start_seq` is `1`, `inc_amount` is `1`, and `id` is `"blogId"`, `"post_id"`, or `"id"`.
   - On new document insert: first attempts upsert with `seq = 1` (via `setDefaultsOnInsert`), and if the counter already existed (or raced with E11000), runs `findOneAndUpdate({ id, reference_value: null }, { $inc: { seq: 1 } }, { new: true })`.

### 1.3 Exact `mongoose-delete@1.0.2` Semantics

Verified directly from `node_modules/mongoose-delete/index.js`:

- `overrideMethods: "all"` (`index.js:119-124`) overrides **only**: `count`, `countDocuments`, `find`, `findOne`, `findOneAndUpdate`, `update`, `updateOne`, `updateMany`, `aggregate`.
- Default `use$neOperator = true` (`index.js:105`): every overridden query injects **`{ deleted: { $ne: true } }`** (`index.js:164, 203`).
- `Model.findById(id)` delegates internally to `this.findOne({ _id: id })` (`node_modules/mongoose/lib/model.js:2113`), so **`Blog.findById` IS filtered by `deleted: { $ne: true }`** (`BlogController.js:55`).
- `Blog.updateOne({ _id: req.params.id }, req.body)` (`BlogController.js:76`) IS overridden, so Mongoose injects `deleted: { $ne: true }` into the filter — soft-deleted blogs cannot be updated (`matchedCount: 0`).
- **`Model.distinct` and `Model.deleteOne` are NOT in `overridableMethods`** (`index.js:119`):
  - `Post.distinct("categories", ...)` (`CategoryController.js:8`) queries **all** documents including soft-deleted ones.
  - `Blog.deleteOne({ _id: req.params.id })` (`BlogController.js:106`, `forceDelete`) deletes both active and soft-deleted documents.
- `Blog.delete({ _id: req.params.id })` (`BlogController.js:86`, `index.js:254-278`): executes `updateManyWithDeleted(filter, { deleted: true, deletedAt: new Date() })` (auto-wrapped in `$set` + `updatedAt` by Mongoose) and returns an **`UpdateWriteOpResult`**, NOT a `DeleteResult`.
- `Blog.restore({ _id: req.params.id })` (`BlogController.js:96`, `index.js:305-320`): executes `updateManyWithDeleted(filter, { $unset: { deleted: true, deletedAt: true, deletedBy: true } })` and returns an **`UpdateWriteOpResult`**. Crucially, **restored documents have NO `deleted` field at all** (not `deleted: false`), which is why queries MUST filter with `deleted: { $ne: true }` rather than `deleted: false`.
- `MeController.js:9,23`: `Blog.countDocumentsWithDeleted({ deleted: true })` and `Blog.findWithDeleted({ deleted: true })` bypass the filter override (`index.js:178-180`).

### 1.4 Exact BSON / JSON Serialization Behavior in Mongoose 8.15.2

Controllers return documents via `res.json(doc)` (`BlogController.js:46`, `PostsController.js:20-29,70`) or `res.json(mongooseToObject(doc))` (`src/util/mongoose.js:1-8`, calling `doc.toObject()`). In Express `res.json(...)` (`JSON.stringify`), both serialize identically:

1. **`_id` (BSON `ObjectId` → JSON `string`)**:
   - `node_modules/bson/lib/bson.cjs:2610-2612`: `ObjectId.prototype.toJSON()` calls `this.toHexString()`, emitting a **24-character lowercase hex string**: `"_id": "507f1f77bcf86cd799439011"`.
   - **Never** MongoDB Extended JSON `{"$oid": "507f1f77bcf86cd799439011"}`.
2. **`createdAt`, `updatedAt`, `deletedAt` (BSON `DateTime` → JSON ISO-8601 UTC `string`)**:
   - V8 `Date.prototype.toJSON()` calls `Date.prototype.toISOString()`, emitting **exact 3-digit millisecond UTC format**: `"2025-06-15T08:30:45.123Z"` and even for whole seconds `"2025-06-15T08:30:45.000Z"`.
   - **Never** MongoDB Extended JSON `{"$date": {"$numberLong": "..."}}` or `{"$date": "..."}`.
   - `deletedAt` is absent from the JSON object when unset (not `null`), because Mongoose omits `undefined` properties in `JSON.stringify`.
3. **`__v: 0` (Mongoose Version Key)**:
   - Default `versionKey: '__v'` (`node_modules/mongoose/lib/schema.js:590`).
   - On insert (`Model.create` / `doc.save()` when `$isNew`), `Model.prototype.$__version(true, obj)` (`node_modules/mongoose/lib/model.js:373, 671-680`) writes **`__v: 0`** into both the MongoDB document and the returned JS object.
   - `updateOne` / `updateMany` do **not** auto-increment `__v` unless explicitly requested; `doc.save()` on an existing document (e.g. `src/config/passport.js:68`) only increments `__v` when array-modification versioning is triggered.
4. **`UpdateWriteOpResult` & `DeleteResult` JSON Shapes**:
   - Returned verbatim by `BlogController.js:78` (`update`), `:88` (`delete`), `:98` (`restore`), `:108` (`forceDelete`).
   - From `node_modules/mongodb/lib/operations/update.js:76-82, 102-108` (`UpdateOneOperation` & `UpdateManyOperation`):
     ```json
     {
       "acknowledged": true,
       "modifiedCount": 1,
       "upsertedId": null,
       "upsertedCount": 0,
       "matchedCount": 1
     }
     ```
   - From `node_modules/mongodb/lib/operations/delete.js:65-68` (`DeleteOneOperation`):
     ```json
     {
       "acknowledged": true,
       "deletedCount": 1
     }
     ```
5. **`ObjectId` Parsing & Cast Errors**:
   - `node_modules/bson/lib/bson.cjs:2530-2567`: `ObjectId` constructor strictly validates string inputs via `ObjectId.validateHexString(s)` — **must be exactly 24 ASCII hex characters `[0-9a-fA-F]{24}`**. (Unlike legacy `bson@4.x`, 12-character strings are rejected with `BSONError: input must be a 24 character hex string, 12 byte Uint8Array, or an integer`.)
   - `node_modules/mongoose/lib/schema/objectId.js:248-252` wraps parsing failure in `CastError` (`node_modules/mongoose/lib/error/cast.js:139-143`):
     `Cast to ObjectId failed for value "<id>" (type string) at path "_id" for model "Blog"`.
   - `CastError` has no `.statusCode`; `src/app/middleware/errorHandle.js:4,13-19` defaults to HTTP **`500`** with `{ "title": "Not Found", "message": "...", "stack": "..." }` (note the `"Not Found"` title bug on line 15 of `errorHandle.js` for status 500!).
6. **Mongoose `distinct` with `$regex` (`src/app/controllers/CategoryController.js:7-11`)**:
   - Calls `await Post.distinct("categories", { categories: { $regex: slug, $options: "i" } })`.
   - Sends MongoDB command `{ distinct: "posts", key: "categories", query: { categories: { $regex: slug, $options: "i" } } }` (`node_modules/mongodb/lib/operations/distinct.js:36-40`).
   - Also executes an unused diagnostic `await Post.find().select("title categories -_id"); console.log(posts);` (`CategoryController.js:9-10`), then returns `res.json(categories || [])` (JSON array of strings).
7. **`bcrypt@6.0.0` (`UserController.js:41,86`, `src/config/passport.js:46`)**:
   - `bcrypt.hash(password, 10)` (`node_modules/bcrypt/bcrypt.js:19-20, 62-63, 147-150`) generates a 16-byte random salt with minor version **`'b'`** and cost **`10`**, producing a 60-character hash prefixed **`$2b$10$...`**.
   - `node_modules/bcrypt/src/bcrypt.cc:219-225`: caps `key_len` at 72 bytes (`if (key_len > 72) key_len = 72; key_len++; /* include the NUL */`) and passes `input.length()` from `std::string` (`bcrypt_node.cc:153,214`), so embedded NUL bytes do **not** terminate the input early in Node's `bcrypt@6.0.0`.
   - `bcrypt.compare(password, hash)` runs asynchronously on libuv's worker pool (`CompareAsyncWorker`, `bcrypt_node.cc:202-242`). If `hash` fails `ValidateSalt` (malformed or `$2y$` prefix — `bcrypt_node.cc:29-37` only accepts `$2a$` and `$2b$`), it resolves to **`false`** without throwing.
8. **`jsonwebtoken@9.0.2` (`UserController.js:87-97`, `passport.js:72-82`, `validateTokenHandler.js:3-25`)**:
   - Signing: `jwt.sign({ user: { username, email, id } }, process.env.ACCESS_TOKEN_SECRET, { expiresIn: "30d" })`.
     - Header (`sign.js:97-101`): `{"alg":"HS256","typ":"JWT"}`.
     - Payload (`sign.js:185-215`, `lib/timespan.js:6-11`, `node_modules/ms/index.js:8,74-75`): `iat = Math.floor(Date.now() / 1000)`, `exp = iat + 2592000` (`30 * 86400` seconds).
     - Secret (`sign.js:119`): raw UTF-8 bytes via `Buffer.from(secretOrPrivateKey)` (NOT base64-decoded).
   - Verification (`validateTokenHandler.js:5-24`):
     - Reads `req.headers.Authorization || req.headers.authorization`, checks `.startsWith("Bearer ")`, takes `authHeader.split(" ")[1]`.
     - `jwt.verify(token, process.env.ACCESS_TOKEN_SECRET, cb)` (`verify.js:132-135, 189`): allows `['HS256', 'HS384', 'HS512']` for symmetric keys, uses **`clockTolerance = 0`** (expires when `now >= exp`), does **not** require `exp` to be present, and sets `req.user = decoded.user`.
     - Missing header/Bearer → `401 { "status": 401, "message": "User is not authorized or token is missing" }`.
     - Invalid/expired token → `401 { "status": 401, "message": "User is not authorized or token is expired" }`.

---

## 2. Recommended Rust Crates, Exact Versions & Feature Flags

All crate versions verified against `crates.io` / `docs.rs` and compatible with `rustc 1.100.1` (Rust 2024 or 2021 edition):

```toml
[dependencies]
# MongoDB v3 driver opting into BSON 3.x (default features include dns-resolver + rustls-tls)
# Source: https://docs.rs/mongodb/3.10.2/mongodb/
# Note: Since mongodb 3.3.0, `bson-3` opts into bson 3.x; without it, mongodb re-exports bson 2.x.
mongodb = { version = "3.10.2", features = ["bson-3"] }
bson = { version = "3.1.0", features = ["serde", "chrono-0_4"] }

# Deterministic millisecond ISO-8601 UTC formatting (YYYY-MM-DDTHH:mm:ss.sssZ)
chrono = { version = "0.4", features = ["serde"] }

# Async cursor iteration (TryStreamExt::try_collect)
futures-util = "0.3"

# Password hashing ($2b$10$ parity with node bcrypt@6.0.0)
# Source: https://docs.rs/bcrypt/0.19.3/bcrypt/
bcrypt = "0.19.3"

# JWT HS256 signing & verification (MSRV 1.88.0; pure-Rust crypto backend avoids C/CMake/NASM on Windows & Alpine)
# Source: https://docs.rs/jsonwebtoken/12.0.0/jsonwebtoken/
jsonwebtoken = { version = "12.0.0", default-features = false, features = ["rust_crypto"] }

serde = { version = "1.0", features = ["derive"] }
serde_json = "1.0"
tokio = { version = "1", features = ["rt-multi-thread", "macros", "sync", "time"] }
```

> **Feature flag rationale**:
> - **`mongodb` `bson-3`**: Starting in `mongodb` 3.3.0 (`github.com/mongodb/mongo-rust-driver/releases`), `mongodb` defaults to `bson 2.x` unless `bson-3` is enabled. Pinning `mongodb = { version = "3.10.2", features = ["bson-3"] }` together with `bson = "3.1.0"` (or importing `mongodb::bson` directly) eliminates two-version `bson` type mismatches (`ObjectId` / `Document` mismatch compiler errors).
> - **`jsonwebtoken` `default-features = false, features = ["rust_crypto"]`**: Since `jsonwebtoken` v10–v12 (`docs.rs/jsonwebtoken/12.0.0`), an explicit crypto provider feature (`rust_crypto` or `aws_lc_rs`) is mandatory; `rust_crypto` avoids C/CMake/NASM toolchain requirements on Windows and `node:20-alpine`/Alpine Docker images, and disabling default `use_pem` trims unused PEM parsing for HS256-only auth.

---

## 3. Concrete Code Mapping & Patterns

### 3.1 Startup Connection, Fail-Fast Ping & Index Initialization

Replaces `src/config/db/index.js:3-12` and Mongoose auto-indexing (`User.js:16,59`, `sequence.js:203`):

```rust
use mongodb::{
    bson::doc,
    options::{ClientOptions, IndexOptions},
    Client, Database, IndexModel,
};

pub async fn connect_db() -> Result<Database, mongodb::error::Error> {
    let uri = std::env::var("MONGO_URI")
        .unwrap_or_else(|_| "mongodb://localhost:27017/blog_express".to_string());

    let client_options = ClientOptions::parse(&uri).await?;
    let default_db_name = client_options
        .default_database
        .clone()
        .unwrap_or_else(|| "blog_express".to_string());

    let client = Client::with_options(client_options)?;
    let db = client.database(&default_db_name);

    // CRITICAL: Client::with_options is lazy; ping matches mongoose.connect()'s fail-fast behavior.
    db.run_command(doc! { "ping": 1 }).await?;

    // Replicate Mongoose schema indexes
    let users = db.collection::<mongodb::bson::Document>("users");
    users
        .create_index(
            IndexModel::builder()
                .keys(doc! { "email": 1 })
                .options(IndexOptions::builder().unique(true).build())
                .build(),
        )
        .await?;
    users
        .create_index(
            IndexModel::builder()
                .keys(doc! { "authProvider": 1, "authProviderId": 1 })
                .options(IndexOptions::builder().sparse(true).build())
                .build(),
        )
        .await?;

    let counters = db.collection::<mongodb::bson::Document>("counters");
    counters
        .create_index(
            IndexModel::builder()
                .keys(doc! { "id": 1, "reference_value": 1 })
                .options(IndexOptions::builder().unique(true).build())
                .build(),
        )
        .await?;

    Ok(db)
}
```

### 3.2 DB Structs vs HTTP JSON DTOs (`_id`, ISO-8601 UTC Dates, `__v: 0`)

**Never** attach `bson::serde_helpers::object_id::AsHexString` or `datetime::AsRfc3339String` directly onto the struct passed to `Collection<T>`, because that would store `_id` and `createdAt` as BSON `String` in MongoDB instead of native BSON `ObjectId` and `UTC DateTime`!

Use **separate DB document structs** (native BSON types) and **JSON response DTOs** (exact Mongoose JSON output):

```rust
use bson::{oid::ObjectId, DateTime as BsonDateTime};
use chrono::{DateTime as ChronoDateTime, SecondsFormat, Utc};
use serde::{Deserialize, Serialize};

/// Format BSON DateTime identically to JS `Date.prototype.toISOString()`
/// (always 3 millisecond digits + trailing 'Z', e.g. "2025-06-15T08:30:45.000Z").
pub fn format_js_iso(dt: BsonDateTime) -> String {
    ChronoDateTime::<Utc>::from_timestamp_millis(dt.timestamp_millis())
        .expect("valid BSON millisecond timestamp")
        .to_rfc3339_opts(SecondsFormat::Millis, true)
}

/// MongoDB storage model for `blogs` collection (native BSON ObjectId & DateTime).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct BlogDoc {
    #[serde(rename = "_id")]
    pub id: ObjectId,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub user_id: Option<i64>,
    #[serde(rename = "blogId", skip_serializing_if = "Option::is_none")]
    pub blog_id: Option<i64>,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub image: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub level: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub slug: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub deleted: Option<bool>,
    #[serde(rename = "deletedAt", skip_serializing_if = "Option::is_none")]
    pub deleted_at: Option<BsonDateTime>,
    #[serde(rename = "createdAt")]
    pub created_at: BsonDateTime,
    #[serde(rename = "updatedAt")]
    pub updated_at: BsonDateTime,
    #[serde(rename = "__v", default)]
    pub v: i32,
}

/// Exact Mongoose JSON representation for HTTP responses.
#[derive(Debug, Clone, Serialize)]
pub struct BlogJson {
    #[serde(rename = "_id")]
    pub id: String, // 24-char lowercase hex, NOT {"$oid": ...}
    #[serde(skip_serializing_if = "Option::is_none")]
    pub user_id: Option<i64>,
    #[serde(rename = "blogId", skip_serializing_if = "Option::is_none")]
    pub blog_id: Option<i64>,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub image: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub level: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub slug: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub deleted: Option<bool>,
    #[serde(rename = "deletedAt", skip_serializing_if = "Option::is_none")]
    pub deleted_at: Option<String>, // ISO-8601 UTC string, NOT {"$date": ...}
    #[serde(rename = "createdAt")]
    pub created_at: String,
    #[serde(rename = "updatedAt")]
    pub updated_at: String,
    #[serde(rename = "__v")]
    pub v: i32,
}

impl From<BlogDoc> for BlogJson {
    fn from(doc: BlogDoc) -> Self {
        Self {
            id: doc.id.to_hex(),
            user_id: doc.user_id,
            blog_id: doc.blog_id,
            name: doc.name,
            description: doc.description,
            image: doc.image,
            level: doc.level,
            slug: doc.slug,
            deleted: doc.deleted,
            deleted_at: doc.deleted_at.map(format_js_iso),
            created_at: format_js_iso(doc.created_at),
            updated_at: format_js_iso(doc.updated_at),
            v: doc.v,
        }
    }
}
```

### 3.3 `UpdateWriteOpResult` & `DeleteResult` JSON Parity Wrappers

Replaces direct serialization of `mongodb::results::UpdateResult` / `DeleteResult` (`BlogController.js:78,88,98,108`):

```rust
use bson::Bson;
use mongodb::results::{DeleteResult, UpdateResult};
use serde::Serialize;

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct UpdateWriteOpResultJson {
    pub acknowledged: bool,
    pub modified_count: u64,
    pub upserted_id: Option<serde_json::Value>,
    pub upserted_count: u64,
    pub matched_count: u64,
}

impl From<UpdateResult> for UpdateWriteOpResultJson {
    fn from(r: UpdateResult) -> Self {
        let upserted_count = u64::from(r.upserted_id.is_some());
        let upserted_id = r.upserted_id.map(|id| match id {
            Bson::ObjectId(oid) => serde_json::Value::String(oid.to_hex()),
            other => serde_json::to_value(other).unwrap_or(serde_json::Value::Null),
        });
        Self {
            acknowledged: true, // default write concern w != 0
            modified_count: r.modified_count,
            upserted_id,
            upserted_count,
            matched_count: r.matched_count,
        }
    }
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct DeleteResultJson {
    pub acknowledged: bool,
    pub deleted_count: u64,
}

impl From<DeleteResult> for DeleteResultJson {
    fn from(r: DeleteResult) -> Self {
        Self {
            acknowledged: true,
            deleted_count: r.deleted_count,
        }
    }
}
```

### 3.4 Atomic Auto-Increment (`mongoose-sequence` Parity)

Matches `node_modules/mongoose-sequence/lib/sequence.js:362-431` on the shared `counters` collection:

```rust
use bson::{doc, Bson, Document};
use mongodb::{options::ReturnDocument, Database};

pub async fn next_sequence(db: &Database, seq_id: &str) -> Result<i64, mongodb::error::Error> {
    let counters = db.collection::<Document>("counters");
    let doc = counters
        .find_one_and_update(
            doc! { "id": seq_id, "reference_value": Bson::Null },
            doc! { "$inc": { "seq": 1_i64 } },
        )
        .upsert(true)
        .return_document(ReturnDocument::After)
        .await?
        .expect("upsert with ReturnDocument::After always returns a document");

    // Existing counters created by Node may store `seq` as Double (f64) or Int32/Int64!
    let seq = match doc.get("seq") {
        Some(Bson::Int64(n)) => *n,
        Some(Bson::Int32(n)) => i64::from(*n),
        Some(Bson::Double(f)) => *f as i64,
        _ => 1,
    };
    Ok(seq)
}
```

### 3.5 Soft-Delete, Restore, `updateOne`, `forceDelete`, and `ObjectId` Parsing

Matches `BlogController.js:53-112` and `MeController.js:6-30`:

```rust
use bson::{doc, oid::ObjectId, DateTime as BsonDateTime, Document};

pub fn parse_object_id(raw: &str, model: &str) -> Result<ObjectId, String> {
    ObjectId::parse_str(raw).map_err(|_| {
        format!(
            "Cast to ObjectId failed for value \"{}\" (type string) at path \"_id\" for model \"{}\"",
            raw, model
        )
    })
}

// Active filter matching mongoose-delete (`use$neOperator = true`)
pub fn active_filter(mut filter: Document) -> Document {
    filter.insert("deleted", doc! { "$ne": true });
    filter
}

// Blog.updateOne({ _id }, req.body) — MUST whitelist schema fields, wrap in `$set`,
// add `deleted: { $ne: true }`, and bump `updatedAt`!
pub async fn update_blog(
    blogs: &mongodb::Collection<BlogDoc>,
    id: ObjectId,
    mut fields: Document, // strictly whitelisted Blog schema fields (no _id/createdAt)
) -> Result<UpdateWriteOpResultJson, mongodb::error::Error> {
    fields.insert("updatedAt", BsonDateTime::now());
    let res = blogs
        .update_one(active_filter(doc! { "_id": id }), doc! { "$set": fields })
        .await?;
    Ok(res.into())
}

// Blog.delete({ _id }) -> UpdateWriteOpResultJson (NOT DeleteResultJson!)
pub async fn soft_delete_blog(
    blogs: &mongodb::Collection<BlogDoc>,
    id: ObjectId,
) -> Result<UpdateWriteOpResultJson, mongodb::error::Error> {
    let now = BsonDateTime::now();
    let res = blogs
        .update_many(
            doc! { "_id": id },
            doc! { "$set": { "deleted": true, "deletedAt": now, "updatedAt": now } },
        )
        .await?;
    Ok(res.into())
}

// Blog.restore({ _id }) -> UpdateWriteOpResultJson with $unset (matches mongoose-delete/index.js:311-317)
pub async fn restore_blog(
    blogs: &mongodb::Collection<BlogDoc>,
    id: ObjectId,
) -> Result<UpdateWriteOpResultJson, mongodb::error::Error> {
    let res = blogs
        .update_many(
            doc! { "_id": id },
            doc! {
                "$unset": { "deleted": true, "deletedAt": true, "deletedBy": true },
                "$set": { "updatedAt": BsonDateTime::now() }
            },
        )
        .await?;
    Ok(res.into())
}

// Blog.deleteOne({ _id }) -> DeleteResultJson (no deleted filter)
pub async fn force_delete_blog(
    blogs: &mongodb::Collection<BlogDoc>,
    id: ObjectId,
) -> Result<DeleteResultJson, mongodb::error::Error> {
    let res = blogs.delete_one(doc! { "_id": id }).await?;
    Ok(res.into())
}
```

### 3.6 `distinct` with `$regex` (`CategoryController.js:8`)

```rust
use bson::{doc, Bson};

pub async fn distinct_categories(
    posts: &mongodb::Collection<PostDoc>,
    slug: &str,
) -> Result<Vec<String>, mongodb::error::Error> {
    // Parity note: mongoose-delete does NOT override `distinct`, so no `deleted` filter is added.
    let filter = doc! {
        "categories": {
            "$regex": slug,
            "$options": "i"
        }
    };
    let values: Vec<Bson> = posts.distinct("categories", filter).await?;
    let categories = values
        .into_iter()
        .filter_map(|v| match v {
            Bson::String(s) => Some(s),
            _ => None,
        })
        .collect();
    Ok(categories)
}
```

### 3.7 `bcrypt` `$2b$10$` Hashing & Verification (`UserController.js:41,86`)

```rust
const BCRYPT_COST: u32 = 10; // Matches bcrypt.hash(password, 10) — NOT bcrypt::DEFAULT_COST (12)!

pub async fn hash_password(password: String) -> Result<String, bcrypt::BcryptError> {
    tokio::task::spawn_blocking(move || bcrypt::hash(password, BCRYPT_COST))
        .await
        .expect("bcrypt hashing task panicked")
}

pub async fn verify_password(password: String, hash: String) -> bool {
    tokio::task::spawn_blocking(move || {
        // Node bcrypt.compare returns `false` on malformed/corrupt hash strings rather than throwing.
        bcrypt::verify(password, &hash).unwrap_or(false)
    })
    .await
    .unwrap_or(false)
}
```

### 3.8 `jsonwebtoken` HS256 30d Sign & Verify (`UserController.js:87-97`, `validateTokenHandler.js:3-25`)

```rust
use jsonwebtoken::{decode, encode, Algorithm, DecodingKey, EncodingKey, Header, Validation};
use serde::{Deserialize, Serialize};
use std::time::{SystemTime, UNIX_EPOCH};

const THIRTY_DAYS_SECS: u64 = 30 * 24 * 60 * 60; // 2_592_000, exact match to ms("30d") / 1000

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct JwtUser {
    pub username: String,
    pub email: String,
    pub id: i64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TokenClaims {
    pub user: JwtUser,
    pub iat: u64,
    pub exp: u64,
}

pub fn sign_access_token(
    user: JwtUser,
    secret: &str,
) -> Result<String, jsonwebtoken::errors::Error> {
    assert!(!secret.is_empty(), "ACCESS_TOKEN_SECRET must not be empty");
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .expect("system clock before UNIX_EPOCH")
        .as_secs();

    let claims = TokenClaims {
        user,
        iat: now,
        exp: now + THIRTY_DAYS_SECS,
    };

    // Header::new(Algorithm::HS256) emits {"typ":"JWT","alg":"HS256"}
    encode(
        &Header::new(Algorithm::HS256),
        &claims,
        &EncodingKey::from_secret(secret.as_bytes()),
    )
}

pub fn verify_access_token(
    token: &str,
    secret: &str,
) -> Result<JwtUser, jsonwebtoken::errors::Error> {
    let mut validation = Validation::new(Algorithm::HS256);
    validation.leeway = 0; // CRITICAL: Rust jsonwebtoken defaults to 60s; Node defaults to 0s!
    // Optionally match Node's HS_ALGS fallback (`verify.js:14,134`):
    // validation.algorithms = vec![Algorithm::HS256, Algorithm::HS384, Algorithm::HS512];

    let data = decode::<TokenClaims>(
        token,
        &DecodingKey::from_secret(secret.as_bytes()),
        &validation,
    )?;
    Ok(data.claims.user)
}
```

---

## 4. Semantic Traps (Where Naive Rust Differs from Node.js / Mongoose)

1. **Default `bson` Serialization Produces Extended JSON Instead of Mongoose JSON**:
   - Serializing `bson::oid::ObjectId` with `serde_json` outputs `{"$oid": "..."}` (`docs.rs/bson/latest/bson/oid/struct.ObjectId.html`), and `bson::DateTime` outputs `{"$date": {"$numberLong": "..."}}` (`docs.rs/bson/latest/bson/struct.DateTime.html`).
   - Conversely, putting `#[serde(with = "bson::serde_helpers::object_id::AsHexString")]` or `datetime::AsRfc3339String` on your **MongoDB model struct** silently stores `_id` and `createdAt` as **BSON `String`** in MongoDB instead of BSON `ObjectId`/`DateTime`, breaking `_id` lookups and chronological sorting with existing Mongoose documents. Always split DB structs from JSON DTOs.
2. **Whole-Second ISO-8601 Milliseconds (`.000Z`)**:
   - `bson::DateTime::try_to_rfc3339_string()` delegates to `time`'s RFC 3339 formatter, which omits fractional seconds when milliseconds equal `0` (`"2025-06-15T08:30:45Z"`). JavaScript's `Date.prototype.toISOString()` **always** emits 3 fractional digits (`"2025-06-15T08:30:45.000Z"`). Use `chrono::DateTime::<Utc>::to_rfc3339_opts(SecondsFormat::Millis, true)`.
3. **`__v: 0` Omission Breaks Response Shape Parity**:
   - MongoDB itself does not create `__v`; Mongoose injects `__v: 0` on every `create`/`save` (`mongoose/lib/model.js:675-678`). Rust inserts must explicitly include `"__v": 0_i32`, and deserialization of legacy or non-Mongoose docs should use `#[serde(rename = "__v", default)]` so missing `__v` doesn't fail deserialization.
4. **Rust `UpdateResult` / `DeleteResult` Missing Fields & Extended JSON `upsertedId`**:
   - Passing `mongodb::results::UpdateResult` directly to `axum::Json` omits `"acknowledged": true` and `"upsertedCount": 0`, and serializes `Some(Bson::ObjectId(_))` as `{"$oid": "..."}` (`docs.rs/mongodb/latest/mongodb/results/struct.UpdateResult.html`).
   - Passing `mongodb::results::DeleteResult` directly omits `"acknowledged": true` (`docs.rs/mongodb/latest/mongodb/results/struct.DeleteResult.html`).
5. **`Blog.updateOne({ _id }, req.body)` Without `$set` Fails in Native Driver**:
   - `BlogController.js:76` passes plain `req.body` directly to `Blog.updateOne`. Mongoose's `castUpdate` (`node_modules/mongoose/lib/helpers/query/castUpdate.js:110-121`) automatically wraps non-`$` keys in `$set`, strips unknown fields (`strict: true`), blocks immutable fields (`_id`, `createdAt`), and injects `updatedAt: new Date()` (`setupTimestamps.js:88-108`).
   - Passing a plain `Document` to Rust `collection.update_one` fails with MongoDB server error (`update document must contain update operators`). Passing unvalidated JSON into `$set` also creates a mass-assignment vulnerability (allowing callers to overwrite `_id`, `user_id`, `blogId`, `deleted`).
6. **`Blog.delete` & `Blog.restore` Return `UpdateWriteOpResult`, and `restore` Uses `$unset`**:
   - Naive Rust that implements `DELETE /api/Blogs/:id` returning `DeleteResult` or filters active docs by `{ "deleted": false }` will break: `mongoose-delete@1.0.2` returns `UpdateWriteOpResult` for both `delete` and `restore`, and `restore` `$unset`s `deleted` completely (`node_modules/mongoose-delete/index.js:311-317`), so `{ "deleted": false }` would hide every restored blog! Always query active docs with `{ "deleted": { "$ne": true } }`.
7. **Lazy `Client::with_uri_str` vs Eager `mongoose.connect`**:
   - `mongodb::Client::with_uri_str` / `Client::with_options` succeeds even when MongoDB is completely down. Without an explicit `db.run_command(doc! { "ping": 1 }).await`, startup will not fail fast like `src/config/db/index.js:9-10`.
8. **BSON Numeric Type Skew (`Double` vs `Int32` vs `Int64`)**:
   - JavaScript `Number` is IEEE-754 `f64` (`typescript.md:17`). Existing documents written by Mongoose/Node may store integer fields (`user_id`, `blogId`, `post_id`, `id`, `__v`, `counters.seq`) as BSON `Int32`, `Int64`, or `Double` (e.g. floats or large values). Deserializing strictly as `i64` can fail if a field is stored as BSON `Double`; use custom numeric deserializers or check `Bson::Int32 | Bson::Int64 | Bson::Double` where reading legacy data.
9. **`ObjectId` Casting & Route Shadowing in `src/routes/blogs.js`**:
   - In `src/routes/blogs.js:10,15`, `GET /:id` is registered **before** `GET /:slug`, so `GET /api/Blogs/some-slug` hits `blogController.edit` → `Blog.findById("some-slug")` → `CastError` → HTTP 500! (Meanwhile `GET /api/Blogs/<24-hex>` works.) Decide explicitly whether to preserve or fix this route-order bug, and note that `ObjectId::parse_str` accepts uppercase/lowercase 24-hex and normalizes `to_hex()` to lowercase (matching `bson@6.10.4` `ObjectId.toHexString()`).
10. **`Post.distinct("categories", { categories: { $regex: slug, $options: "i" } })` Edge Cases**:
    - `mongoose-delete` does **not** override `distinct`, so soft-deleted posts contribute categories.
    - MongoDB `distinct` on an array field returns **all** elements of `categories` from matching documents — including sibling tags in the same array that do **not** match `$regex`! Do not replace this with a Rust-side filter unless intentionally changing behavior.
    - Unescaped regex metacharacters in `slug` (e.g. `[`, `(`) cause MongoDB server error code 51091 (`BadValue`) → 500 in Node.
    - Note `typescript.md:37-38`: Rust `regex` crate `(?i)` does Unicode case folding, whereas MongoDB `$regex` runs server-side PCRE2 — keeping `$regex` in MongoDB preserves exact query parity.
11. **`mongoose.plugin(slug)` Global Double-Registration & `speakingurl` vs `formatSlug` Mismatch**:
    - `Post.js:35` registers `mongoose.plugin(slug, { separator: "-", lang: false, truncate: 120, symbols: false })` globally, and `Blog.js:25` registers `mongoose.plugin(slug)` (`lang: "en"`) globally (`node_modules/mongoose/lib/mongoose.js:768-773`). Because `Post` loads before `Blog` (`src/routes/index.js:1-4`), `Blog` runs **both** plugins and its slug uses `lang: "en"` (`&` → `"and"`), while `Post` uses `lang: false, symbols: false` (`.` → `"-"`, e.g. `"Node.js"` → `"node-js"`), which even diverges from `src/util/format.js:9` `formatSlug` (`"Node.js"` → `"nodejs"`).
12. **`bcrypt` Traps**:
    - **Cost mismatch**: Rust `bcrypt::DEFAULT_COST` is **`12`** (4× slower), whereas Node `UserController.js:41` and `passport.js:46` hardcode cost **`10`**. Always pass `10`.
    - **Blocking the Tokio runtime**: `bcrypt::hash` / `bcrypt::verify` are synchronous CPU-bound (~60–100 ms at cost 10); calling them directly in an `async fn` handler stalls Tokio worker threads. Always offload via `tokio::task::spawn_blocking`.
    - **Malformed hash handling**: Node `bcrypt.compare(pw, "bad")` returns `false`; Rust `bcrypt::verify(pw, "bad")` returns `Err(BcryptError::InvalidHash)`. Use `.unwrap_or(false)` for parity.
    - **72-byte & NUL-byte edge cases**: Both Node `bcrypt@6.0.0` (`bcrypt.cc:222-224`, `blowfish.cc:460`, where 18 × 4 = 72 bytes are consumed) and Rust `bcrypt@0.19.3` (`src/lib.rs`, `copy_len = len.min(72)`) produce identical `$2b$10$` hashes for all UTF-8 passwords up to and beyond 72 bytes (do **not** use `non_truncating_verify`, which rejects >72-byte or externally hashed passwords). Embedded `\0` bytes in passwords are rare in HTTP JSON strings but can cause interoperability divergence across bcrypt implementations.
    - **Version prefix**: Node `bcrypt@6.0.0` only accepts `$2a$` and `$2b$` (`bcrypt_node.cc:30-35`, rejecting `$2y$`), while Rust `bcrypt@0.19.3` generates `$2b$` (`Version::TwoB`) by default and verifies `$2a$`/`$2b$`/`$2x$`/`$2y$`.
13. **`jsonwebtoken` v12 Traps**:
    - **Leeway mismatch**: `Validation::new(Algorithm::HS256)` sets **`leeway = 60` seconds** (`docs.rs/jsonwebtoken/latest/jsonwebtoken/struct.Validation.html`), keeping expired tokens valid for an extra minute; Node `jsonwebtoken@9.0.2` defaults `clockTolerance` to **`0`** (`verify.js:189`). Explicitly set `validation.leeway = 0`.
    - **Missing `exp` claim**: Rust `Validation::new` defaults `required_spec_claims = {"exp"}`, rejecting tokens without `exp`; Node `jwt.verify` accepts them unless checked.
    - **Secret encoding**: Use `EncodingKey::from_secret(secret.as_bytes())` — never `from_base64_secret` — and reject empty `ACCESS_TOKEN_SECRET` at startup (Node throws at sign/verify time; Rust would silently sign with an empty key).
    - **Missing crypto backend feature**: `jsonwebtoken` v12 requires `features = ["rust_crypto"]` or `features = ["aws_lc_rs"]` (or installing a custom `CryptoProvider`); without one, signing/verifying panics at runtime (`CHANGELOG.md` v12.0.0).
    - **`UserController.js:29-38` Missing `return` Bug**: In Node `register()`, missing `return` after `res.status(400).json(...)` causes execution to fall through into `bcrypt.hash` + `User.create` and throw `ERR_HTTP_HEADERS_SENT`. Rust handlers naturally return early with `return Err(...)`, avoiding duplicate DB writes.
    - **Case-sensitive `Authorization` header & `"Bearer "` parsing**: Express lowercases incoming HTTP headers (`req.headers.authorization`), and `validateTokenHandler.js:8` splits on `" "` (`Bearer <token>`) taking index `[1]`. In Axum, use `headers.get(axum::http::header::AUTHORIZATION)` and `val.strip_prefix("Bearer ").map(|rest| rest.split(' ').next().unwrap_or(""))` to match.

---

## 5. Primary Sources Cited

- Repository sources: `src/config/db/index.js:1-13`, `src/server.js:52`, `src/app/models/Blog.js:1-29`, `src/app/models/Post.js:1-44`, `src/app/models/User.js:1-63`, `src/app/controllers/BlogController.js:1-115`, `src/app/controllers/PostsController.js:1-78`, `src/app/controllers/CategoryController.js:1-18`, `src/app/controllers/MeController.js:1-34`, `src/app/controllers/UserController.js:1-122`, `src/app/middleware/validateTokenHandler.js:1-26`, `src/app/middleware/errorHandle.js:1-38`, `src/config/passport.js:39-88`, `src/routes/blogs.js:8-15`, `src/routes/index.js:1-19`, `src/util/mongoose.js:1-8`, `src/util/format.js:1-14`, `.env.example:1-44`.
- Installed `node_modules` sources: `mongoose@8.15.2` (`lib/mongoose.js:598-773`, `lib/model.js:358-420,671-714,2103-2250`, `lib/schema.js:590`, `lib/schema/objectId.js:227-253`, `lib/cast/objectid.js:6-29`, `lib/error/cast.js:19-152`, `lib/helpers/query/castUpdate.js:101-165`, `lib/helpers/timestamps/setupTimestamps.js:15-110`), `mongodb@6.16.0` (`lib/operations/update.js:61-110`, `lib/operations/delete.js:53-89`, `lib/operations/distinct.js:11-59`), `bson@6.10.4` (`lib/bson.cjs:2503-2691`), `mongoose-delete@1.0.2` (`index.js:95-320`), `mongoose-sequence@6.0.1` (`lib/sequence.js:40-431`), `mongoose-slug-generator@1.0.4` (`lib/slug-generator.js:7-117`), `bcrypt@6.0.0` (`bcrypt.js:11-232`, `src/bcrypt.cc:149-250`, `src/bcrypt_node.cc:16-242`, `src/blowfish.cc:390-489`), `jsonwebtoken@9.0.2` (`sign.js:86-252`, `verify.js:21-262`, `lib/timespan.js:1-18`), `ms@2.1.3` (`index.js:5-103`).
- Rust-anything TS/JS guide: `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`.
- Rust primary docs:
  - `mongodb` v3.10.2: https://docs.rs/mongodb/3.10.2/mongodb/ (`Client`, `Collection`, `action::Find`, `results::UpdateResult`, `results::DeleteResult`, `bson-3` feature)
  - `bson` v3.1.0: https://docs.rs/bson/3.1.0/bson/ (`oid::ObjectId`, `DateTime`, `serde_helpers`)
  - `chrono` v0.4: https://docs.rs/chrono/latest/chrono/enum.SecondsFormat.html
  - `bcrypt` v0.19.3: https://docs.rs/bcrypt/0.19.3/bcrypt/ & https://github.com/Keats/rust-bcrypt (`src/lib.rs`)
  - `jsonwebtoken` v12.0.0: https://docs.rs/jsonwebtoken/12.0.0/jsonwebtoken/ (`Validation`, `Header`, `EncodingKey`, `DecodingKey`, `rust_crypto`)
