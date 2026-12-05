# Rust Migration Research: `mongoose-sequence` (`v6.0.1`)

> **Target codebase:** `d:\NFCNCProjects\cnc-blog\cnc-blog-backend`
> **Locked JS versions:** `mongoose-sequence@6.0.1`, `mongoose@8.15.2`, `async@3.2.5`, `lodash@4.17.21`, `mongodb@6.16.0`, `bson@6.10.4` (`package.json:22,24`, `package-lock.json`)
> **Target Rust toolchain:** `rustc 1.100.1` (Rust 2024 / 2021 edition)
> **Primary sources inspected:**
> - `src/app/models/User.js`, `src/app/models/Post.js`, `src/app/models/Blog.js`
> - `src/app/controllers/UserController.js`, `src/app/controllers/PostsController.js`, `src/app/controllers/BlogController.js`, `src/config/passport.js`, `src/routes/auth.js`
> - `mongoose-sequence@6.0.1`: `index.js`, `lib/sequence.js`, `lib/sequence_archive.js`, `test/sequence.test.js`, `README.md` (<https://github.com/ramiel/mongoose-sequence>)
> - `async@3.2.5`: `retry.js`
> - `bson@6.10.4`: `lib/bson.cjs` (verified JS number -> BSON type encoding)
> - `mongodb` Rust crate `3.10.2` (<https://docs.rs/mongodb/3.10.2/mongodb/>) and `bson` Rust crate `3.1.0` (<https://docs.rs/bson/3.1.0/bson/>)
> - MongoDB `SERVER-14322` (concurrent upsert duplicate key on unique index, referenced in `mongoose-sequence@6.0.1/lib/sequence.js:423-425`)
> - `C:\Users\HieuLM\.gemini\config\skills\rust-anything\languages\typescript.md`

---

## 1. Exact Current Node.js Behavior in `cnc-blog-backend`

### 1.1 Plugin Registration & Configured Sequences

All three models register `mongoose-sequence` with default options except `inc_field`:

| Model | File:Line | Plugin Call | Counter `id` (`sequence.js:72`) | `inc_field` | `reference_value` (`sequence.js:145-146`) | `start_seq` | `inc_amount` | Counter Collection |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| `User` | `src/app/models/User.js:3,6,61` | `User.plugin(autoIncrement, { inc_field: "id" })` | `"id"` | `"id"` | `null` | `1` | `1` | `"counters"` |
| `Post` | `src/app/models/Post.js:5,13,41` | `Post.plugin(autoIncrement, { inc_field: "post_id" })` | `"post_id"` | `"post_id"` | `null` | `1` | `1` | `"counters"` |
| `Blog` | `src/app/models/Blog.js:5,13,26` | `Blog.plugin(autoIncrement, { inc_field: "blogId" })` | `"blogId"` | `"blogId"` | `null` | `1` | `1` | `"counters"` |

Notes on option defaults (`mongoose-sequence@6.0.1/lib/sequence.js:40-73`):
- `id`: defaults to `inc_field` when `reference_fields` is `null` (`sequence.js:72`).
- `reference_fields`: defaults to `null` -> `this._useReference = false` (`sequence.js:57-59`), so `_getCounterReferenceField(doc)` always returns `null` (`sequence.js:145-146`).
- `start_seq: 1`, `inc_amount: 1`, `disable_hooks: false`, `collection_name: 'counters'`, `parallel_hooks: true`, `exclusive: true` (`sequence.js:40-50`).
- Neither `setNext` nor `counterReset` is called anywhere in `cnc-blog-backend/src/`.

### 1.2 Downstream Consumers of Sequence IDs in `cnc-blog-backend`

- **`User.id`**:
  - Real schema field `id: { type: Number }` (`User.js:6`), overriding Mongoose's default virtual `id` (hex `_id`).
  - Embedded in JWT payload `{ user: { username, email, id: user.id } }` and login response `{ token, userId: user.id }` (`UserController.js:92,100`, `src/config/passport.js:77`, `src/routes/auth.js:42`).
  - Stored as foreign key `user_id` (`Number`) in `Post` (`PostsController.js:65`, `Post.js:8-12`) and `Blog` (`BlogController.js:44`, `Blog.js:8-12`).
  - Checked for ownership in `BlogController.js:62`: `blogDetail.user_id !== +req.user.id`.
  - Updated SSO login calls `await user.save()` on an existing `User` (`src/config/passport.js:68`); because `doc.isNew === false`, `mongoose-sequence` does **not** re-increment `User.id` (`sequence.js:230-233`).
- **`Post.post_id`**: Returned in `POST /api/Posts`, `GET /api/Posts`, `GET /api/Posts/:slug`. No unique index on `posts.post_id`.
- **`Blog.blogId`**: Returned in `POST /api/Blogs`, `GET /api/Blogs`, `GET /api/Blogs/:id`, `GET /api/Me/stored/blogs`, `GET /api/Me/trash/blogs`. No unique index on `blogs.blogId`.

### 1.3 Exact MongoDB `counters` Collection Schema & Indexes

From `mongoose-sequence@6.0.1/lib/sequence.js:183-211`:

```js
const CounterSchema = mongoose.Schema(
  {
    id: { type: String, required: true },
    reference_value: { type: mongoose.Schema.Types.Mixed, required: true },
    seq: { type: Number, default: this._options.start_seq, required: true },
  },
  {
    collection: this._options.collection_name, // 'counters'
    validateBeforeSave: false,
    versionKey: false,
    _id: false,
  },
);
CounterSchema.index({ id: 1, reference_value: 1 }, { unique: true });
```

- **Collection name:** `counters` (shared across `User`, `Post`, and `Blog` via separate Mongoose models `Counter_id`, `Counter_post_id`, `Counter_blogId`, `sequence.js:197`).
- **Exact stored BSON document shape in `counters`:**
  ```json
  {
    "_id": { "$oid": "674d..." },
    "id": "post_id",
    "reference_value": null,
    "seq": 1
  }
  ```
  - `_id`: MongoDB server auto-generates an `ObjectId` upon upsert even though `CounterSchema` sets `_id: false` (`sequence.js:194`); Mongoose simply omits `_id` from the schema/update payload.
  - `__v`: **Absent** (`versionKey: false`, `sequence.js:193`).
  - `createdAt` / `updatedAt`: **Absent** (`timestamps` not enabled).
  - `id`: BSON `String` (`"id"`, `"post_id"`, or `"blogId"`).
  - `reference_value`: BSON `Null` (`0x0A`) for all three non-scoped sequences in `cnc-blog-backend`.
  - `seq`: BSON `Int32` (`0x10`) for values `0..=2_147_483_647` (verified directly against `bson@6.10.4/lib/bson.cjs`: `BSON.serialize({ seq: 1 })` emits type byte `0x10` Int32; `2147483648` switches to `0x01` Double!).
- **Exact index on `counters` (`sequence.js:203`):**
  - Keys: `{ id: 1, reference_value: 1 }`
  - Options: `{ unique: true }`
  - Auto-generated MongoDB index name: `id_1_reference_value_1`
- **Indexes on target collections (`users`, `posts`, `blogs`):**
  - `mongoose-sequence` adds **NO** index (not even unique!) on `users.id`, `posts.post_id`, or `blogs.blogId` (`sequence.js:164-175`).

### 1.4 Exact Hook & Atomic Increment Execution Flow in Node.js

From `mongoose-sequence@6.0.1/lib/sequence.js:219-267,362-431`:

1. Registers a parallel `pre('save', true, hook)` hook (`sequence.js:262-263`).
2. Guard (`sequence.js:230-233`): `if (!doc.isNew) { cb(); return; }` — fires **only** on initial insert (`doc.save()` / `Model.create(...)`), never on updates (`save()` of existing doc, `updateOne`, `findOneAndUpdate`) and never on `insertMany` (`README.md:297-299`).
3. **Step A — `_createCounter` (`sequence.js:392-431`):**
   ```js
   counterModel.findOneAndUpdate(
     { id, reference_value: null },
     {},
     { upsert: true, new: true, setDefaultsOnInsert: true, includeResultMetadata: true }
   )
   ```
   - On the **very first** insert for a given `id`, Mongoose translates `setDefaultsOnInsert: true` into `$setOnInsert: { seq: 1 }`. MongoDB inserts `{ _id: ObjectId(), id, reference_value: null, seq: 1 }` and returns `lastErrorObject.updatedExisting === false`. `_createCounter` returns `startSeq` (`1`) directly without running Step B (`sequence.js:414-419`).
   - On **concurrent first upserts**, MongoDB may throw `E11000` (`SERVER-14322`) against the unique index `{ id: 1, reference_value: 1 }`; `_createCounter` catches `err.code === 11000` and returns `null` (`sequence.js:426-429`), causing execution to fall through to Step B.
   - On **subsequent** inserts, the counter already exists -> `lastErrorObject.updatedExisting === true` -> returns `null` -> falls through to Step B.
4. **Step B — `_setNextCounter` (`sequence.js:362-382`):**
   ```js
   this._counterModel.findOneAndUpdate(
     { id, reference_value: null },
     { $inc: { seq: 1 } },
     { new: true, upsert: false }
   )
   ```
   - Wrapped in `async.retry({ times: 0 }, retryable, callback)` (`sequence.js:381`). Because `async@3.2.5/retry.js:148` computes `acc.times = +t.times || DEFAULT_TIMES` (`+0` is falsy), this actually retries up to **5 times** with `0ms` interval!
   - Sets `doc.set(inc_field, seq)` (`sequence.js:240,248`) — overwriting any caller-supplied value on a new document!

### 1.5 Equivalence of Single-Op Atomic `find_one_and_update` in Rust

For every sequence in `cnc-blog-backend`, `start_seq == 1` and `inc_amount == 1`. Under those parameters, Node.js's two-step `_createCounter` + `_setNextCounter` is **wire- and state-identical** to a **single atomic MongoDB `findAndModify` (`find_one_and_update`)** with:

- Filter: `{ "id": id, "reference_value": Bson::Null }`
- Update: `{ "$inc": { "seq": 1_i32 } }`
- Options: `upsert: true`, `return_document: ReturnDocument::After`

Proof of exact DB equivalence:
- **Counter absent (first call):** MongoDB upserts `{ _id: ObjectId(), id, reference_value: null, seq: 0 + 1 = 1 }` (BSON `Int32(1)`) and returns `seq = 1`.
- **Counter present with `seq = N`:** MongoDB atomically increments `seq` to `N + 1` and returns `N + 1`.
- **Concurrent first upsert (`SERVER-14322`):** If two concurrent requests race before the counter document exists, the loser receives MongoDB command error code `11000` (`DuplicateKey`). Retrying the exact same `find_one_and_update` immediately hits the newly inserted document, atomically increments `seq` from `1` to `2`, and returns `2`!
- *(Note: If a future sequence ever uses `start_seq != inc_amount`, e.g., `start_seq = 100, inc_amount = 1`, a single `$inc` upsert would produce `1` instead of `100`; in that general case use Node.js's two-step `$setOnInsert` + `$inc` or a MongoDB 4.2+ pipeline update `[{ $set: { seq: { $add: [{ $ifNull: ["$seq", start_seq - inc_amount] }, inc_amount] } } }]`.)*

---

## 2. Recommended Rust Crates & Exact Versions / Feature Flags

Verified against crates.io and docs.rs on 2026-12-02 for `rustc 1.100.1`:

```toml
[dependencies]
mongodb = { version = "3.10.2", default-features = false, features = ["compat-3-3-0", "bson-3", "rustls-tls", "dns-resolver"] }
bson = { version = "3.1.0", features = ["serde"] }
serde = { version = "1.0.229", features = ["derive"] }
```

Key `mongodb 3.10.2` APIs verified on docs.rs:
- `Collection::find_one_and_update(filter, update).upsert(true).return_document(ReturnDocument::After).await` (<https://docs.rs/mongodb/3.10.2/mongodb/action/struct.FindOneAndUpdate.html>)
- `mongodb::options::{ReturnDocument, IndexOptions}` and `mongodb::IndexModel` (<https://docs.rs/mongodb/3.10.2/mongodb/struct.IndexModel.html>)
- `mongodb::error::{ErrorKind, CommandError, WriteFailure, WriteError}` (<https://docs.rs/mongodb/3.10.2/mongodb/error/enum.ErrorKind.html>, `struct.CommandError.html`, `struct.WriteError.html`)

---

## 3. Concrete Rust Code Mapping & Pattern

```rust
use bson::{Bson, doc};
use mongodb::{
    Collection, Database, IndexModel,
    error::{CommandError, Error as MongoError, ErrorKind, Result as MongoResult, WriteError, WriteFailure},
    options::{IndexOptions, ReturnDocument},
};
use serde::{Deserialize, Serialize};

pub const COUNTERS_COLLECTION: &str = "counters";
pub const SEQ_USER_ID: &str = "id";
pub const SEQ_POST_ID: &str = "post_id";
pub const SEQ_BLOG_ID: &str = "blogId";

#[derive(Debug, Deserialize, Serialize)]
struct CounterDoc {
    id: String,
    reference_value: Bson,
    /// Accepts BSON Int32, Int64, or Double (in case Node.js or manual edits wrote f64/i64).
    #[serde(deserialize_with = "deserialize_bson_seq")]
    seq: i64,
}

fn deserialize_bson_seq<'de, D>(deserializer: D) -> Result<i64, D::Error>
where
    D: serde::Deserializer<'de>,
{
    match Bson::deserialize(deserializer)? {
        Bson::Int32(v) => Ok(i64::from(v)),
        Bson::Int64(v) => Ok(v),
        Bson::Double(v) if v.is_finite() && v.fract() == 0.0 => Ok(v as i64),
        other => Err(serde::de::Error::custom(format!(
            "expected numeric counter seq, found {other:?}"
        ))),
    }
}

fn is_duplicate_key_error(err: &MongoError) -> bool {
    matches!(
        err.kind.as_ref(),
        // `findAndModify` (`find_one_and_update`) returns E11000 as a CommandError!
        ErrorKind::Command(CommandError { code: 11000, .. })
            | ErrorKind::Write(WriteFailure::WriteError(WriteError { code: 11000, .. }))
    )
}

pub struct SequenceGenerator {
    counters: Collection<CounterDoc>,
}

impl SequenceGenerator {
    pub fn new(db: &Database) -> Self {
        Self {
            counters: db.collection::<CounterDoc>(COUNTERS_COLLECTION),
        }
    }

    /// Creates the exact unique index created by `mongoose-sequence@6.0.1/lib/sequence.js:203`:
    /// `{ id: 1, reference_value: 1 }`, `{ unique: true }` (index name `id_1_reference_value_1`).
    /// Call once at application startup.
    pub async fn ensure_indexes(&self) -> MongoResult<()> {
        let index = IndexModel::builder()
            .keys(doc! { "id": 1, "reference_value": 1 })
            .options(IndexOptions::builder().unique(true).build())
            .build();
        self.counters.create_index(index).await?;
        Ok(())
    }

    /// Atomically increments and returns the next sequence number (`start_seq = 1`, `inc_amount = 1`).
    /// Uses `1_i32` so BSON `seq` stays `Int32` (matching `bson@6.10.4` in Node.js) until i32::MAX.
    /// Retries on MongoDB SERVER-14322 concurrent-upsert E11000 (up to 5 attempts, matching `async.retry`).
    pub async fn next(&self, counter_id: &str) -> MongoResult<i64> {
        let filter = doc! {
            "id": counter_id,
            "reference_value": Bson::Null,
        };
        let update = doc! {
            "$inc": { "seq": 1_i32 },
        };

        let mut last_err: Option<MongoError> = None;
        for _ in 0..5 {
            match self
                .counters
                .find_one_and_update(filter.clone(), update.clone())
                .upsert(true)
                .return_document(ReturnDocument::After)
                .await
            {
                Ok(Some(counter)) => return Ok(counter.seq),
                Ok(None) => {
                    return Err(MongoError::custom(format!(
                        "counters upsert for '{counter_id}' unexpectedly returned None"
                    )));
                }
                Err(err) if is_duplicate_key_error(&err) => {
                    last_err = Some(err);
                    continue;
                }
                Err(err) => return Err(err),
            }
        }

        Err(last_err.expect("loop executed at least once"))
    }
}
```

### 3.1 Usage at Document Creation Sites

- `POST /api/Users` (`UserController.register`) and Authentik SSO user creation (`passport.js:48`):
  1. Run input validation and check `User.find_one({ username })` / `User.find_one({ email })` **before** calling `seq.next(SEQ_USER_ID)` (matching Mongoose running validation before `pre('save')`).
  2. Call `let id = seq.next(SEQ_USER_ID).await?;` and insert the `UserDoc` with `id` (BSON `Int32` when `i32::try_from(id).is_ok()`, or `i64`).
  3. On existing-user SSO update (`passport.js:58-69`), do **not** call `seq.next`.
- `POST /api/Posts` (`PostsController.Create`): validate required fields, then `let post_id = seq.next(SEQ_POST_ID).await?;`.
- `POST /api/Blogs` (`BlogController.create`): validate required fields, then `let blog_id = seq.next(SEQ_BLOG_ID).await?;`.

---

## 4. Semantic Traps

1. **Missing `reference_value: null` in the `counters` filter creates duplicate/split counters!**
   - `mongoose-sequence@6.0.1` creates a compound unique index `{ id: 1, reference_value: 1 }` (`sequence.js:203`) and ALWAYS queries `{ id, reference_value: null }` for unscoped sequences (`sequence.js:145-146,369,400-403`).
   - If Rust queries `{ "id": "post_id" }` **without** `"reference_value": Bson::Null`, then on upsert MongoDB inserts `{ id: "post_id", seq: 1 }` without `reference_value` — which **collides with `E11000`** against an existing `{ id: "post_id", reference_value: null }` doc (because MongoDB unique indexes treat missing fields as `null`) OR, on a fresh DB, creates a doc missing `reference_value` that violates Mongoose's `reference_value: { required: true }` schema if Node.js shares the DB!
2. **Default `ReturnDocument` in `mongodb` Rust driver is `Before`, NOT `After` (`docs.rs/mongodb/3.10.2`)**
   - Omitting `.return_document(ReturnDocument::After)` causes the very first upsert to return `Ok(None)` and subsequent calls to return the **stale** (`N - 1`) sequence number — causing off-by-one duplicate IDs!
3. **`SERVER-14322` duplicate key error on `find_one_and_update` is `ErrorKind::Command`, NOT `ErrorKind::Write`**
   - Under concurrent first inserts against the unique index `{ id: 1, reference_value: 1 }`, MongoDB's `findAndModify` command returns E11000 as a **command error** (`ErrorKind::Command(CommandError { code: 11000, .. })`), whereas `insert_one`/`update_one` return `ErrorKind::Write(WriteFailure::WriteError(WriteError { code: 11000, .. }))`.
   - Matching only `ErrorKind::Write` misses `SERVER-14322` on `find_one_and_update` and fails concurrent cold-start requests!
4. **BSON numeric type promotion (`Int32` vs `Int64` vs `Double`)**
   - Verified with `bson@6.10.4`: JavaScript `Number` integers in `[-2^31, 2^31 - 1]` serialize as BSON **`Int32` (`0x10`)**, and larger integers serialize as BSON **`Double` (`0x01`)** (see also `typescript.md` on JS `number` being `f64`).
   - In MongoDB, `$inc: { seq: 1_i64 }` promotes an existing `Int32` counter to BSON **`Int64` (`NumberLong`)**, whereas `$inc: { seq: 1_i32 }` preserves `Int32` parity with Node.js (and MongoDB automatically promotes `Int32` to `Int64` if it ever overflows `i32::MAX`).
   - Conversely, when **reading** `seq`, `User.id`, `Post.post_id`, `Blog.blogId`, or `user_id` from MongoDB, accept `Int32`, `Int64`, and integral `Double` (via a custom deserializer or `i64`) because documents edited via MongoDB Shell (`mongosh` defaults numbers to `Double` unless `Int32()` is used) or JS values > `i32::MAX` may be stored as `Double`!
5. **Exact counter `id` casing mismatch (`id` vs `post_id` vs `blogId`)**
   - `User` uses `"id"`, `Post` uses `"post_id"` (`snake_case`), and `Blog` uses `"blogId"` (`camelCase`) (`User.js:61`, `Post.js:41`, `Blog.js:26`). Using `"blog_id"` instead of `"blogId"` would start a brand-new counter at `1` instead of continuing the existing `blogs` sequence in a shared database!
6. **Sequence gaps on DB write failure & hard/soft deletes**
   - In Mongoose, `pre('save')` runs **after** schema validation (`validate`) and **before** MongoDB `insertOne`. If `User.create` passes validation and increments `counters.id`, then fails MongoDB's unique `email` index (`User.js:16`, E11000), the counter is **never rolled back** — gaps in `id` / `post_id` / `blogId` are normal and expected.
   - Similarly, `Blog.delete` (soft delete) and `Blog.deleteOne` (force delete) **never** decrement `counters.blogId`.
7. **Caller-supplied IDs on new documents are unconditionally overwritten**
   - `mongoose-sequence@6.0.1/lib/sequence.js:230-251` checks only `if (!doc.isNew)` — it does **not** check whether `doc[inc_field]` is already set. Any `id` / `post_id` / `blogId` passed to `create()` is overwritten by the next counter value.
8. **`User.id` vs MongoDB `_id` duality**
   - `User` documents have **both** `_id: ObjectId` and `id: Number` (`User.js:6`). JWT tokens (`UserController.js:92`), `Post.user_id`, and `Blog.user_id` reference the numeric `User.id`, **never** `_id`. Meanwhile `BlogController.js` routes (`/:id`, `/:id/restore`, `/:id/force`) query `blogs._id` (`ObjectId`), **not** `blogs.blogId`!
9. **Non-default `start_seq != inc_amount` caveat**
   - Single-op `$inc` + `upsert: true` only produces `start_seq` on first insert when `start_seq == inc_amount` (true for all 3 models here: `1 == 1`). Do not reuse single-op `$inc` blindly if a new model ever configures `start_seq: 1000, inc_amount: 1`.
10. **No `counters` document exists until the first insert for that model**
    - `mongoose-sequence` creates the unique index on model registration (`sequence.js:203`) but inserts counter documents lazily on first `save()` (`sequence.js:398-411`). Code must never assume the `counters` document is pre-seeded.
