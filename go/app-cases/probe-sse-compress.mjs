// Live SSE + response compression parity probe for the Go (or Rust) server binary.
// Verifies all 4 live 200 SSE routes (headers, initial `event: connected` frame, no passive
// online marking for `?presence=background`) and `br`/`gzip`/small-response `Vary` behavior.

import { spawn } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import zlib from "node:zlib";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const DEFAULT_BIN = path.resolve(__dirname, "..", "app", "bin", "server.exe");
const SERVER_EXE = process.argv[2] || DEFAULT_BIN;
const PORT = Number(process.env.PROBE_PORT || 18766);
const SECRET = "cnc-blog-go-parity-test-secret-2026";
const U_ALICE = "11111111-1111-4111-8111-111111111101";

function b64url(s) {
  return Buffer.from(s)
    .toString("base64")
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/g, "");
}

const hdr = b64url(JSON.stringify({ alg: "HS256", typ: "JWT" }));
const pay = b64url(
  JSON.stringify({
    user: { username: "alice", email: "alice@example.com", id: U_ALICE },
    iat: 1700000000,
    exp: 4102444800,
  })
);
const sig = b64url(
  crypto.createHmac("sha256", SECRET).update(`${hdr}.${pay}`).digest()
);
const TOK_ALICE = `${hdr}.${pay}.${sig}`;

const tmpCwd = path.join(os.tmpdir(), "cnc-go-probe-cwd");
fs.mkdirSync(tmpCwd, { recursive: true });

const child = spawn(SERVER_EXE, [], {
  cwd: tmpCwd,
  env: {
    ...process.env,
    PORT: String(PORT),
    HOST_NAME: "127.0.0.1",
    NODE_ENV: "development",
    DATABASE_URL:
      "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog_go_record",
    ACCESS_TOKEN_SECRET: SECRET,
    SESSION_SECRET: "cnc-blog-go-parity-session-secret-2026",
    CORS_ORIGIN: "http://localhost:3000,http://localhost:3001",
    APP_URL: "http://localhost:3000",
    IMAGES_DIR:
      process.env.IMAGES_DIR ||
      path.join(os.tmpdir(), "cnc-blog-go-record-images"),
    BACKEND_URL: "",
    RAUTHY_ISSUER: "",
    RAUTHY_CLIENT_ID: "",
    RAUTHY_CLIENT_SECRET: "",
    RAUTHY_CALLBACK_URL: "",
    LIVEKIT_URL: "",
    LIVEKIT_API_KEY: "",
    LIVEKIT_API_SECRET: "",
    S3_ENDPOINT: "",
    S3_PUBLIC_URL: "",
    S3_BUCKET: "",
    S3_CHAT_BUCKET: "",
    S3_REGION: "",
    S3_ACCESS_KEY_ID: "",
    S3_SECRET_ACCESS_KEY: "",
  },
  stdio: ["ignore", "pipe", "pipe"],
});

let stderrBuf = "";
child.stderr.on("data", (d) => {
  stderrBuf += d.toString("utf8");
});

function reqRaw(reqPath, headers = {}, readFirstFrameOnly = false) {
  return new Promise((resolve, reject) => {
    const req = http.request(
      { host: "127.0.0.1", port: PORT, path: reqPath, method: "GET", headers },
      (res) => {
        const chunks = [];
        let settled = false;
        res.on("data", (c) => {
          chunks.push(c);
          if (readFirstFrameOnly && !settled) {
            const buf = Buffer.concat(chunks);
            if (buf.toString("utf8").includes("\n\n")) {
              settled = true;
              req.destroy();
              resolve({
                status: res.statusCode,
                headers: res.headers,
                body: buf,
              });
            }
          }
        });
        res.on("end", () => {
          if (!settled) {
            settled = true;
            resolve({
              status: res.statusCode,
              headers: res.headers,
              body: Buffer.concat(chunks),
            });
          }
        });
        res.on("error", () => {});
      }
    );
    req.setTimeout(5000, () => {
      req.destroy();
      reject(new Error(`timeout on ${reqPath}`));
    });
    req.on("error", (e) => {
      if (!readFirstFrameOnly) reject(e);
    });
    req.end();
  });
}

async function waitReady() {
  for (let i = 0; i < 40; i++) {
    if (child.exitCode !== null) {
      throw new Error(
        `server exited prematurely (${child.exitCode}): ${stderrBuf.trim()}`
      );
    }
    try {
      const r = await reqRaw("/health");
      if (r.status === 200) return r;
    } catch {}
    await new Promise((r) => setTimeout(r, 150));
  }
  throw new Error(`server not ready on port ${PORT}: ${stderrBuf.trim()}`);
}

const failures = [];
function check(name, cond, detail) {
  if (!cond) {
    failures.push(`${name}: ${detail}`);
    console.log(`FAIL ${name}: ${detail}`);
  } else {
    console.log(`PASS ${name}: ${detail}`);
  }
}

try {
  const health = await waitReady();
  check(
    "health",
    health.status === 200 &&
      health.headers["content-type"] === "application/json; charset=utf-8",
    `status=${health.status} len=${health.body.length} vary=${health.headers.vary} body=${health.body.toString("utf8")}`
  );

  // 1. All 4 live SSE routes
  const sseSpecs = [
    {
      name: "sse-comments",
      path: "/api/posts/seeded-rust-post/comments/stream",
      cc: "no-cache, no-transform",
      frame:
        'event: connected\ndata: {"postId":"22222222-2222-4222-8222-222222222201","postSlug":"seeded-rust-post"}\n\n',
    },
    {
      name: "sse-notifications",
      path: `/api/notifications/stream?token=${TOK_ALICE}`,
      cc: "private, no-store, no-cache, no-transform",
      frame: 'event: connected\ndata: {"unreadCount":2}\n\n',
    },
    {
      name: "sse-chat-stream-bg",
      path: `/api/chat/stream?token=${TOK_ALICE}&presence=background`,
      cc: "private, no-store, no-cache, no-transform",
      frame: 'event: connected\ndata: {"totalUnread":0}\n\n',
    },
    {
      name: "sse-chat-events",
      path: `/api/chat/events?token=${TOK_ALICE}`,
      cc: "private, no-store, no-cache, no-transform",
      frame: 'event: connected\ndata: {"totalUnread":0}\n\n',
    },
  ];

  for (const spec of sseSpecs) {
    const r = await reqRaw(spec.path, {}, true);
    const frameStr = r.body.toString("utf8");
    const ok =
      r.status === 200 &&
      r.headers["content-type"] === "text/event-stream" &&
      r.headers["cache-control"] === spec.cc &&
      r.headers["x-accel-buffering"] === "no" &&
      r.headers.vary === "Origin" &&
      r.headers.etag === undefined &&
      frameStr === spec.frame;
    check(
      spec.name,
      ok,
      `status=${r.status} ct=${r.headers["content-type"]} cc=${r.headers["cache-control"]} xab=${r.headers["x-accel-buffering"]} vary=${r.headers.vary} etag=${r.headers.etag} frame=${JSON.stringify(frameStr)}`
    );
  }

  // 2. Passive SSE background connect must NOT mark alice online
  const pres = await reqRaw(`/api/chat/presence?userIds=${U_ALICE}`, {
    authorization: `Bearer ${TOK_ALICE}`,
  });
  const presBody = pres.body.toString("utf8");
  check(
    "presence-after-bg-sse",
    pres.status === 200 && presBody.includes('"isOnline":false'),
    presBody
  );

  // 3. Compression: br preferred over gzip on equal q
  const br = await reqRaw("/api/Posts", { "accept-encoding": "gzip, br" });
  let brDecomp = "";
  try {
    brDecomp = zlib.brotliDecompressSync(br.body).toString("utf8");
  } catch (e) {
    brDecomp = `ERR:${e.message}`;
  }
  check(
    "compress-br",
    br.status === 200 &&
      br.headers["content-encoding"] === "br" &&
      br.headers.vary === "accept-encoding, Origin" &&
      typeof br.headers.etag === "string" &&
      br.headers.etag.startsWith('W/"') &&
      brDecomp.startsWith('{"posts":['),
    `ce=${br.headers["content-encoding"]} vary=${br.headers.vary} etag=${br.headers.etag} cl=${br.headers["content-length"]} decomp_ok=${brDecomp.startsWith('{"posts":[')}`
  );

  // 4. Compression: gzip
  const gz = await reqRaw("/api/Posts", { "accept-encoding": "gzip" });
  let gzDecomp = "";
  try {
    gzDecomp = zlib.gunzipSync(gz.body).toString("utf8");
  } catch (e) {
    gzDecomp = `ERR:${e.message}`;
  }
  check(
    "compress-gzip",
    gz.status === 200 &&
      gz.headers["content-encoding"] === "gzip" &&
      gz.headers.vary === "accept-encoding, Origin" &&
      typeof gz.headers.etag === "string" &&
      gz.headers.etag.startsWith('W/"') &&
      gzDecomp.startsWith('{"posts":['),
    `ce=${gz.headers["content-encoding"]} vary=${gz.headers.vary} etag=${gz.headers.etag} decomp_ok=${gzDecomp.startsWith('{"posts":[')}`
  );

  // 5. Small response (<32B): uncompressed, Vary: Origin only
  const small = await reqRaw("/api/chat/calls/config", {
    authorization: `Bearer ${TOK_ALICE}`,
    "accept-encoding": "gzip, br",
  });
  check(
    "compress-small-20b",
    small.status === 200 &&
      small.headers["content-encoding"] === undefined &&
      small.headers.vary === "Origin" &&
      small.body.toString("utf8") === '{"configured":false}',
    `ce=${small.headers["content-encoding"]} vary=${small.headers.vary} body=${small.body.toString("utf8")}`
  );

  console.log(
    `PROBE_SUMMARY: ${9 - failures.length}/9 passed, ${failures.length} failed`
  );
  if (failures.length > 0) {
    process.exitCode = 1;
  }
} finally {
  child.kill();
}
