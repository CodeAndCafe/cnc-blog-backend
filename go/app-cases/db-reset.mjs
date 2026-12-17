// Deterministic reset & seed script for the isolated `cnc_blog_go_record` PostgreSQL DB
// and the temporary local `IMAGES_DIR` used by `go-anything app record --http` / `app replay`.
// NEVER touches the default `cnc_blog` database.

import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const DB_NAME = "cnc_blog_go_record";
const CONTAINER = process.env.CNC_PG_CONTAINER || "cnc-blog-postgres";
const PG_USER = process.env.CNC_PG_USER || "cnc_blog";

// Safety guard: refuse to ever target the default database.
const dbUrl = process.env.DATABASE_URL || "";
if (dbUrl && !dbUrl.includes(DB_NAME)) {
  console.error(`Refusing to reset DB: DATABASE_URL does not target ${DB_NAME}`);
  process.exit(1);
}

const seedSqlPath = path.join(__dirname, "seed.sql");
const seedSql = fs.readFileSync(seedSqlPath);

execFileSync(
  "docker",
  [
    "exec",
    "-i",
    CONTAINER,
    "psql",
    "-U",
    PG_USER,
    "-d",
    DB_NAME,
    "-v",
    "ON_ERROR_STOP=1",
    "-q",
  ],
  { input: seedSql, stdio: ["pipe", "inherit", "inherit"] }
);

const imagesDir =
  process.env.IMAGES_DIR || path.join(os.tmpdir(), "cnc-blog-go-record-images");
fs.rmSync(imagesDir, { recursive: true, force: true });
fs.mkdirSync(imagesDir, { recursive: true });

// Static fixture file for GET/HEAD /images/test-fixture.txt
fs.writeFileSync(
  path.join(imagesDir, "test-fixture.txt"),
  "cnc-blog-static-image-fixture\n",
  "utf8"
);
// Hidden dotfile that MUST be rejected with 404 HTML
fs.writeFileSync(path.join(imagesDir, ".secret"), "do-not-serve\n", "utf8");

// Seeded local chat attachment (text/plain, 26 bytes, for 200/HEAD/206/416)
const attDir = path.join(
  imagesDir,
  "chat-attachments",
  "55555555-5555-4555-8555-555555555501"
);
fs.mkdirSync(attDir, { recursive: true });
fs.writeFileSync(
  path.join(attDir, "77777777-7777-4777-8777-777777777701"),
  "abcdefghijklmnopqrstuvwxyz",
  "ascii"
);

// Seeded local inline-allowed PNG attachment (1x1 transparent PNG)
const png1x1 = Buffer.from(
  "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII=",
  "base64"
);
fs.writeFileSync(
  path.join(attDir, "77777777-7777-4777-8777-777777777702"),
  png1x1
);
