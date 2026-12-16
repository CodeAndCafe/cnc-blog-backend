//! Pure-Rust AWS Signature Version 4 (SigV4) path-style S3 client for SeaweedFS / S3-compatible
//! object storage. Uses only existing dependencies (`sha2`, `chrono`, `url`, `oidc_http`, `rustls`,
//! `futures-util`, `axum`) with `#![forbid(unsafe_code)]`.

use std::fmt;
use std::time::Duration;

use axum::body::Body;
use axum::http::StatusCode;
use chrono::{DateTime, Utc};
use futures_util::stream;
use sha2::{Digest, Sha256};
use url::Url;

use super::config::S3Config;

const S3_CONNECT_TIMEOUT_SECS: u64 = 10;
const S3_REQUEST_TIMEOUT_SECS: u64 = 120;
const S3_USER_AGENT: &str = "cnc-blog-api/1.0";
const AWS_EMPTY_SHA256: &str = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";

/// Streamed S3 `GetObject` response payload + metadata.
pub struct S3ObjectStream {
    pub status: StatusCode,
    pub content_length: Option<u64>,
    pub content_type: Option<String>,
    pub content_range: Option<String>,
    pub accept_ranges: Option<String>,
    pub body: Body,
}

/// Error returned by [`S3Client::get_object_stream`] and [`S3Client::get_object_with_range`].
#[derive(Debug)]
pub enum S3GetError {
    NotFound,
    RangeNotSatisfiable { content_range: Option<String> },
    Upstream(String),
}

/// Signed request metadata produced by [`sign_s3_request`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SignedS3Headers {
    pub url: String,
    pub host: String,
    pub canonical_uri: String,
    pub amz_date: String,
    pub payload_hash: String,
    pub authorization: String,
}

/// Pure-Rust path-style S3 client holding its own dedicated HTTP pool (10s connect / 120s timeout /
/// redirects disabled).
#[derive(Clone)]
pub struct S3Client {
    config: S3Config,
    http: oidc_http::Client,
    host_header: String,
    base_path: String,
}

impl fmt::Debug for S3Client {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("S3Client")
            .field("config", &self.config)
            .field("host_header", &self.host_header)
            .finish()
    }
}

/// Pure-Rust RFC 2104 HMAC-SHA256.
pub fn hmac_sha256(key: &[u8], msg: &[u8]) -> [u8; 32] {
    const BLOCK_SIZE: usize = 64;
    let mut k_block = [0u8; BLOCK_SIZE];
    if key.len() > BLOCK_SIZE {
        let hashed = Sha256::digest(key);
        k_block[..32].copy_from_slice(&hashed);
    } else {
        k_block[..key.len()].copy_from_slice(key);
    }

    let mut ipad = [0x36u8; BLOCK_SIZE];
    let mut opad = [0x5cu8; BLOCK_SIZE];
    for i in 0..BLOCK_SIZE {
        ipad[i] ^= k_block[i];
        opad[i] ^= k_block[i];
    }

    let mut inner = Sha256::new();
    inner.update(ipad);
    inner.update(msg);
    let inner_digest = inner.finalize();

    let mut outer = Sha256::new();
    outer.update(opad);
    outer.update(inner_digest);
    let outer_digest = outer.finalize();

    let mut out = [0u8; 32];
    out.copy_from_slice(&outer_digest);
    out
}

/// Lowercase hexadecimal encoder for SHA-256 and HMAC-SHA256 digests.
pub fn hex_encode(bytes: &[u8]) -> String {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    let mut out = String::with_capacity(bytes.len() * 2);
    for &b in bytes {
        out.push(HEX[(b >> 4) as usize] as char);
        out.push(HEX[(b & 0x0f) as usize] as char);
    }
    out
}

/// AWS SigV4 RFC 3986 URI percent-encoder (uppercase hex; preserves unreserved `A-Za-z0-9-_.~`,
/// and `/` when `encode_slash` is `false`).
pub fn aws_uri_encode(input: &str, encode_slash: bool) -> String {
    const HEX_UPPER: &[u8; 16] = b"0123456789ABCDEF";
    let mut out = String::with_capacity(input.len());
    for &b in input.as_bytes() {
        let is_unreserved = b.is_ascii_alphanumeric() || matches!(b, b'-' | b'_' | b'.' | b'~');
        if is_unreserved || (!encode_slash && b == b'/') {
            out.push(b as char);
        } else {
            out.push('%');
            out.push(HEX_UPPER[(b >> 4) as usize] as char);
            out.push(HEX_UPPER[(b & 0x0f) as usize] as char);
        }
    }
    out
}

fn sha256_hex(bytes: &[u8]) -> String {
    if bytes.is_empty() {
        return AWS_EMPTY_SHA256.to_string();
    }
    hex_encode(&Sha256::digest(bytes))
}

fn parse_endpoint_host_and_base_path(endpoint: &str) -> Result<(String, String), String> {
    let parsed =
        Url::parse(endpoint).map_err(|e| format!("invalid S3_ENDPOINT URL ({endpoint}): {e}"))?;
    if !matches!(parsed.scheme(), "http" | "https") {
        return Err(format!(
            "S3_ENDPOINT must use http:// or https:// ({endpoint})"
        ));
    }
    let host = parsed
        .host_str()
        .ok_or_else(|| format!("S3_ENDPOINT is missing host ({endpoint})"))?;
    let host_header = match parsed.port() {
        Some(port) => format!("{host}:{port}"),
        None => host.to_string(),
    };
    let base_path = parsed.path().trim_end_matches('/').to_string();
    Ok((host_header, base_path))
}

/// Build the path-style canonical URI (`/{bucket}/{key}`) with RFC 3986 segment encoding.
pub fn build_path_style_uri(base_path: &str, bucket: &str, key: &str) -> String {
    let encoded_bucket = aws_uri_encode(bucket, true);
    let trimmed_key = key.trim_start_matches('/');
    let encoded_key = aws_uri_encode(trimmed_key, false);
    if base_path.is_empty() {
        format!("/{encoded_bucket}/{encoded_key}")
    } else {
        format!("{base_path}/{encoded_bucket}/{encoded_key}")
    }
}

/// Compute AWS SigV4 request headers for a path-style S3 request at an explicit UTC timestamp.
#[allow(clippy::too_many_arguments)]
pub fn sign_s3_request(
    config: &S3Config,
    host_header: &str,
    base_path: &str,
    method: &str,
    bucket: &str,
    key: &str,
    payload: &[u8],
    content_type: Option<&str>,
    now: DateTime<Utc>,
) -> SignedS3Headers {
    let amz_date = now.format("%Y%m%dT%H%M%SZ").to_string();
    let date_stamp = now.format("%Y%m%d").to_string();
    let payload_hash = sha256_hex(payload);
    let canonical_uri = build_path_style_uri(base_path, bucket, key);
    let trimmed_endpoint = config.endpoint.trim_end_matches('/');
    let origin = trimmed_endpoint
        .strip_suffix(base_path)
        .unwrap_or(trimmed_endpoint);
    let url = format!("{origin}{canonical_uri}");

    let (canonical_headers, signed_headers) = match content_type {
        Some(ct) => {
            let trimmed_ct = ct.trim();
            (
                format!(
                    "content-type:{trimmed_ct}\nhost:{host_header}\nx-amz-content-sha256:{payload_hash}\nx-amz-date:{amz_date}\n"
                ),
                "content-type;host;x-amz-content-sha256;x-amz-date",
            )
        }
        None => (
            format!(
                "host:{host_header}\nx-amz-content-sha256:{payload_hash}\nx-amz-date:{amz_date}\n"
            ),
            "host;x-amz-content-sha256;x-amz-date",
        ),
    };

    let canonical_request = format!(
        "{method}\n{canonical_uri}\n\n{canonical_headers}\n{signed_headers}\n{payload_hash}"
    );
    let canonical_request_hash = sha256_hex(canonical_request.as_bytes());
    let credential_scope = format!("{date_stamp}/{}/s3/aws4_request", config.region);
    let string_to_sign =
        format!("AWS4-HMAC-SHA256\n{amz_date}\n{credential_scope}\n{canonical_request_hash}");

    let secret_key = format!("AWS4{}", config.secret_access_key);
    let k_date = hmac_sha256(secret_key.as_bytes(), date_stamp.as_bytes());
    let k_region = hmac_sha256(&k_date, config.region.as_bytes());
    let k_service = hmac_sha256(&k_region, b"s3");
    let k_signing = hmac_sha256(&k_service, b"aws4_request");
    let signature = hex_encode(&hmac_sha256(&k_signing, string_to_sign.as_bytes()));

    let authorization = format!(
        "AWS4-HMAC-SHA256 Credential={}/{credential_scope}, SignedHeaders={signed_headers}, Signature={signature}",
        config.access_key_id
    );

    SignedS3Headers {
        url,
        host: host_header.to_string(),
        canonical_uri,
        amz_date,
        payload_hash,
        authorization,
    }
}

impl S3Client {
    /// Build a dedicated S3 HTTP client (10s connect, 120s timeout, no redirects) for `config`.
    pub fn new(config: S3Config) -> Result<Self, String> {
        let (host_header, base_path) = parse_endpoint_host_and_base_path(&config.endpoint)?;
        let _ = rustls::crypto::ring::default_provider().install_default();
        let http = oidc_http::Client::builder()
            .user_agent(S3_USER_AGENT)
            .connect_timeout(Duration::from_secs(S3_CONNECT_TIMEOUT_SECS))
            .timeout(Duration::from_secs(S3_REQUEST_TIMEOUT_SECS))
            .redirect(oidc_http::redirect::Policy::none())
            .build()
            .map_err(|e| format!("failed to build S3 HTTP client: {e}"))?;

        Ok(Self {
            config,
            http,
            host_header,
            base_path,
        })
    }

    /// Bucket storing public blog/CV/avatar images (`S3_BUCKET`).
    pub fn blog_bucket(&self) -> &str {
        &self.config.bucket
    }

    /// Bucket storing private chat attachments (`S3_CHAT_BUCKET` if set, otherwise `S3_BUCKET`).
    pub fn chat_bucket(&self) -> &str {
        &self.config.chat_bucket
    }

    /// Build the public URL `{S3_PUBLIC_URL}/{encoded_key}` for a blog image key.
    pub fn public_blog_url(&self, key: &str) -> String {
        let encoded_key = aws_uri_encode(key.trim_start_matches('/'), false);
        format!(
            "{}/{encoded_key}",
            self.config.public_url.trim_end_matches('/')
        )
    }

    /// Upload an object via SigV4-signed path-style `PUT /{bucket}/{key}`.
    pub async fn put_object(
        &self,
        bucket: &str,
        key: &str,
        body: Vec<u8>,
        content_type: &str,
    ) -> Result<(), String> {
        let signed = sign_s3_request(
            &self.config,
            &self.host_header,
            &self.base_path,
            "PUT",
            bucket,
            key,
            &body,
            Some(content_type),
            Utc::now(),
        );

        let resp = self
            .http
            .put(&signed.url)
            .header("Content-Type", content_type)
            .header("x-amz-content-sha256", &signed.payload_hash)
            .header("x-amz-date", &signed.amz_date)
            .header("Authorization", &signed.authorization)
            .body(body)
            .send()
            .await
            .map_err(|e| format!("S3 PUT request failed: {e}"))?;

        let status = resp.status();
        if !status.is_success() {
            let err_body = resp.text().await.unwrap_or_default();
            let snippet: String = err_body.chars().take(256).collect();
            return Err(format!("S3 PUT returned HTTP {status}: {snippet}"));
        }
        Ok(())
    }

    /// Stream an object via SigV4-signed path-style `GET /{bucket}/{key}` wrapped in `Body::from_stream`.
    pub async fn get_object_stream(
        &self,
        bucket: &str,
        key: &str,
    ) -> Result<S3ObjectStream, S3GetError> {
        self.get_object_with_range(bucket, key, None).await
    }

    /// Stream an object via SigV4-signed path-style `GET /{bucket}/{key}` with an optional
    /// validated HTTP `Range` header (e.g. `bytes=0-1023`, `bytes=1024-`, `bytes=-512`).
    /// Preserves `200 OK`, `206 Partial Content`, `Content-Range`, `Accept-Ranges`,
    /// `Content-Length`, and `416 Range Not Satisfiable`.
    /// Note: per AWS SigV4, `Range` does not need to be listed in `SignedHeaders` (which stay
    /// strictly `host;x-amz-content-sha256;x-amz-date`).
    pub async fn get_object_with_range(
        &self,
        bucket: &str,
        key: &str,
        range: Option<&str>,
    ) -> Result<S3ObjectStream, S3GetError> {
        let signed = sign_s3_request(
            &self.config,
            &self.host_header,
            &self.base_path,
            "GET",
            bucket,
            key,
            b"",
            None,
            Utc::now(),
        );

        let mut req = self
            .http
            .get(&signed.url)
            .header("x-amz-content-sha256", &signed.payload_hash)
            .header("x-amz-date", &signed.amz_date)
            .header("Authorization", &signed.authorization);

        if let Some(range_val) = range.map(str::trim).filter(|r| !r.is_empty()) {
            req = req.header("Range", range_val);
        }

        let resp = req
            .send()
            .await
            .map_err(|e| S3GetError::Upstream(format!("S3 GET request failed: {e}")))?;

        let status = resp.status();
        if status == oidc_http::StatusCode::NOT_FOUND {
            return Err(S3GetError::NotFound);
        }
        if status == oidc_http::StatusCode::RANGE_NOT_SATISFIABLE {
            let content_range = resp
                .headers()
                .get("content-range")
                .and_then(|v| v.to_str().ok())
                .map(str::to_owned);
            return Err(S3GetError::RangeNotSatisfiable { content_range });
        }
        if status != oidc_http::StatusCode::OK && status != oidc_http::StatusCode::PARTIAL_CONTENT {
            let err_body = resp.text().await.unwrap_or_default();
            let snippet: String = err_body.chars().take(256).collect();
            return Err(S3GetError::Upstream(format!(
                "S3 GET returned HTTP {status}: {snippet}"
            )));
        }

        let axum_status = if status == oidc_http::StatusCode::PARTIAL_CONTENT {
            StatusCode::PARTIAL_CONTENT
        } else {
            StatusCode::OK
        };

        let content_length = resp.content_length().or_else(|| {
            resp.headers()
                .get("content-length")
                .and_then(|v| v.to_str().ok())
                .and_then(|s| s.trim().parse::<u64>().ok())
        });
        let content_type = resp
            .headers()
            .get("content-type")
            .and_then(|v| v.to_str().ok())
            .map(str::to_owned);
        let content_range = resp
            .headers()
            .get("content-range")
            .and_then(|v| v.to_str().ok())
            .map(str::to_owned);
        let accept_ranges = resp
            .headers()
            .get("accept-ranges")
            .and_then(|v| v.to_str().ok())
            .map(str::to_owned);

        let byte_stream = stream::try_unfold(resp, |mut response| async move {
            match response.chunk().await {
                Ok(Some(chunk)) => Ok(Some((chunk, response))),
                Ok(None) => Ok(None),
                Err(err) => Err(std::io::Error::other(err.to_string())),
            }
        });

        Ok(S3ObjectStream {
            status: axum_status,
            content_length,
            content_type,
            content_range,
            accept_ranges,
            body: Body::from_stream(byte_stream),
        })
    }

    /// Delete an object via SigV4-signed path-style `DELETE /{bucket}/{key}` (treats 404 as idempotent).
    pub async fn delete_object(&self, bucket: &str, key: &str) -> Result<(), String> {
        let signed = sign_s3_request(
            &self.config,
            &self.host_header,
            &self.base_path,
            "DELETE",
            bucket,
            key,
            b"",
            None,
            Utc::now(),
        );

        let resp = self
            .http
            .delete(&signed.url)
            .header("x-amz-content-sha256", &signed.payload_hash)
            .header("x-amz-date", &signed.amz_date)
            .header("Authorization", &signed.authorization)
            .send()
            .await
            .map_err(|e| format!("S3 DELETE request failed: {e}"))?;

        let status = resp.status();
        if status.is_success() || status == oidc_http::StatusCode::NOT_FOUND {
            return Ok(());
        }
        let err_body = resp.text().await.unwrap_or_default();
        let snippet: String = err_body.chars().take(256).collect();
        Err(format!("S3 DELETE returned HTTP {status}: {snippet}"))
    }
}

#[cfg(test)]
mod tests {
    use axum::body::to_bytes;
    use chrono::TimeZone;
    use tokio::io::{AsyncReadExt, AsyncWriteExt};
    use tokio::net::TcpListener;

    use super::*;

    fn sample_s3_config(endpoint: &str) -> S3Config {
        S3Config {
            endpoint: endpoint.to_string(),
            public_url: format!("{endpoint}/cnc-blog"),
            bucket: "cnc-blog".to_string(),
            chat_bucket: "cnc-blog-chat".to_string(),
            region: "us-east-1".to_string(),
            access_key_id: "AKIAIOSFODNN7EXAMPLE".to_string(),
            secret_access_key: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY".to_string(),
        }
    }

    #[test]
    fn hmac_sha256_matches_rfc_4231_test_vectors() {
        // RFC 4231 Test Case 1
        assert_eq!(
            hex_encode(&hmac_sha256(&[0x0b; 20], b"Hi There")),
            "b0344c61d8db38535ca8afceaf0bf12b881dc200c9833da726e9376c2e32cff7"
        );
        // RFC 4231 Test Case 2
        assert_eq!(
            hex_encode(&hmac_sha256(b"Jefe", b"what do ya want for nothing?")),
            "5bdcc146bf60754e6a042426089575c75a003f089d2739839dec58b964ec3843"
        );
        // RFC 4231 Test Case 6 (key longer than 64-byte SHA-256 block size)
        assert_eq!(
            hex_encode(&hmac_sha256(
                &[0xaa; 131],
                b"Test Using Larger Than Block-Size Key - Hash Key First"
            )),
            "60e431591ee0b67f0d8a26aacbf5b77f8e0bc6213728c5140546040f0ee37f54"
        );
    }

    #[test]
    fn aws_uri_encode_follows_rfc3986_and_handles_slashes_spaces_and_utf8() {
        assert_eq!(
            aws_uri_encode("blog/images/1700-hello world_~1.png", false),
            "blog/images/1700-hello%20world_~1.png"
        );
        assert_eq!(aws_uri_encode("a/b+c%20d", true), "a%2Fb%2Bc%2520d");
        // Vietnamese UTF-8 ("ảnh.png") percent-encoded with uppercase hex
        assert_eq!(
            aws_uri_encode("blog/images/ảnh.png", false),
            "blog/images/%E1%BA%A3nh.png"
        );
    }

    #[test]
    fn sigv4_signing_key_and_path_style_authorization_match_aws_spec() {
        // Verify AWS SigV4 official signing key derivation vector for 20130524 / us-east-1 / s3
        let k_date = hmac_sha256(b"AWS4wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", b"20130524");
        let k_region = hmac_sha256(&k_date, b"us-east-1");
        let k_service = hmac_sha256(&k_region, b"s3");
        let k_signing = hmac_sha256(&k_service, b"aws4_request");
        assert_eq!(
            hex_encode(&k_signing),
            "dbb893acc010964918f1fd433add87c70e8b0db6be30c1fbeafefa5ec6ba8378"
        );

        let cfg = sample_s3_config("https://s3.codeandcafe.com");
        let now = Utc
            .with_ymd_and_hms(2026, 12, 15, 10, 30, 0)
            .single()
            .expect("valid timestamp");
        let (host, base_path) =
            parse_endpoint_host_and_base_path(&cfg.endpoint).expect("valid endpoint");
        assert_eq!(host, "s3.codeandcafe.com");
        assert_eq!(base_path, "");

        let signed = sign_s3_request(
            &cfg,
            &host,
            &base_path,
            "PUT",
            "cnc-blog",
            "blog/images/1700-my photo.png",
            b"png-bytes",
            Some("image/png"),
            now,
        );
        assert_eq!(
            signed.url,
            "https://s3.codeandcafe.com/cnc-blog/blog/images/1700-my%20photo.png"
        );
        assert_eq!(
            signed.canonical_uri,
            "/cnc-blog/blog/images/1700-my%20photo.png"
        );
        assert_eq!(signed.amz_date, "20261215T103000Z");
        assert_eq!(
            signed.payload_hash,
            hex_encode(&Sha256::digest(b"png-bytes"))
        );
        assert!(signed.authorization.starts_with(
            "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20261215/us-east-1/s3/aws4_request, SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date, Signature="
        ));
        assert!(!signed.authorization.contains("user-agent"));
        // Deterministic signature check
        let signed_again = sign_s3_request(
            &cfg,
            &host,
            &base_path,
            "PUT",
            "cnc-blog",
            "blog/images/1700-my photo.png",
            b"png-bytes",
            Some("image/png"),
            now,
        );
        assert_eq!(signed.authorization, signed_again.authorization);

        // Non-default port is preserved in Host header.
        let (local_host, _) =
            parse_endpoint_host_and_base_path("http://127.0.0.1:8333").expect("local endpoint");
        assert_eq!(local_host, "127.0.0.1:8333");
    }

    #[test]
    fn public_blog_url_and_debug_redaction_work_correctly() {
        let cfg = sample_s3_config("https://s3.codeandcafe.com");
        let client = S3Client::new(cfg).expect("build S3Client");
        assert_eq!(client.blog_bucket(), "cnc-blog");
        assert_eq!(client.chat_bucket(), "cnc-blog-chat");
        assert_eq!(
            client.public_blog_url("blog/images/1700-my cover.png"),
            "https://s3.codeandcafe.com/cnc-blog/blog/images/1700-my%20cover.png"
        );
        let debug = format!("{client:?}");
        assert!(debug.contains("[REDACTED]"));
        assert!(!debug.contains("wJalrXUtnFEMI"));
    }

    #[tokio::test]
    async fn s3_client_round_trips_put_get_stream_and_delete_over_path_style_http() {
        let listener = TcpListener::bind("127.0.0.1:0")
            .await
            .expect("bind mock s3");
        let addr = listener.local_addr().expect("local addr");

        let server = tokio::spawn(async move {
            let mut captured = Vec::new();
            for response_bytes in [
                b"HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".to_vec(),
                b"HTTP/1.1 200 OK\r\nContent-Type: application/pdf\r\nContent-Length: 11\r\nConnection: close\r\n\r\nhello-world".to_vec(),
                b"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".to_vec(),
                b"HTTP/1.1 204 No Content\r\nConnection: close\r\n\r\n".to_vec(),
            ] {
                let (mut sock, _) = listener.accept().await.expect("accept");
                let mut buf = vec![0u8; 4096];
                let n = sock.read(&mut buf).await.expect("read req");
                captured.push(String::from_utf8_lossy(&buf[..n]).into_owned());
                sock.write_all(&response_bytes).await.expect("write resp");
            }
            captured
        });

        let cfg = sample_s3_config(&format!("http://{addr}"));
        let client = S3Client::new(cfg).expect("build S3Client");

        client
            .put_object(
                client.chat_bucket(),
                "chat/conv-1/att-1/hello file.pdf",
                b"hello-world".to_vec(),
                "application/pdf",
            )
            .await
            .expect("put_object");

        let streamed = client
            .get_object_stream(client.chat_bucket(), "chat/conv-1/att-1/hello file.pdf")
            .await
            .expect("get_object_stream");
        assert_eq!(streamed.content_length, Some(11));
        assert_eq!(streamed.content_type.as_deref(), Some("application/pdf"));
        let got_bytes = to_bytes(streamed.body, 1024).await.expect("read body");
        assert_eq!(got_bytes.as_ref(), b"hello-world");

        let missing = client
            .get_object_stream(client.chat_bucket(), "chat/conv-1/att-1/missing.pdf")
            .await;
        assert!(matches!(missing, Err(S3GetError::NotFound)));

        client
            .delete_object(client.chat_bucket(), "chat/conv-1/att-1/hello file.pdf")
            .await
            .expect("delete_object");

        let reqs = server.await.expect("server join");
        assert_eq!(reqs.len(), 4);
        for req in &reqs {
            let lower = req.to_ascii_lowercase();
            assert!(
                lower.contains("user-agent: cnc-blog-api/1.0"),
                "expected explicit User-Agent header to pass Cloudflare Browser Integrity Check, got:\n{req}"
            );
            assert!(
                !lower.contains("signedheaders=") || !lower.contains("user-agent;"),
                "user-agent must NOT be included in SigV4 SignedHeaders:\n{req}"
            );
        }
        assert!(
            reqs[0].starts_with("PUT /cnc-blog-chat/chat/conv-1/att-1/hello%20file.pdf HTTP/1.1")
        );
        assert!(
            reqs[0]
                .to_ascii_lowercase()
                .contains("authorization: aws4-hmac-sha256 ")
        );
        assert!(
            reqs[0]
                .to_ascii_lowercase()
                .contains("x-amz-content-sha256: ")
        );
        assert!(
            reqs[0]
                .to_ascii_lowercase()
                .contains("signedheaders=content-type;host;x-amz-content-sha256;x-amz-date")
        );
        assert!(
            reqs[1].starts_with("GET /cnc-blog-chat/chat/conv-1/att-1/hello%20file.pdf HTTP/1.1")
        );
        assert!(
            reqs[1]
                .to_ascii_lowercase()
                .contains("signedheaders=host;x-amz-content-sha256;x-amz-date")
        );
        assert!(
            reqs[3]
                .starts_with("DELETE /cnc-blog-chat/chat/conv-1/att-1/hello%20file.pdf HTTP/1.1")
        );
    }

    #[tokio::test]
    async fn s3_client_get_object_with_range_preserves_206_416_and_headers() {
        let listener = TcpListener::bind("127.0.0.1:0")
            .await
            .expect("bind mock s3");
        let addr = listener.local_addr().expect("local addr");

        let server = tokio::spawn(async move {
            let mut captured = Vec::new();
            for response_bytes in [
                b"HTTP/1.1 206 Partial Content\r\nContent-Type: video/mp4\r\nContent-Length: 5\r\nContent-Range: bytes 0-4/11\r\nAccept-Ranges: bytes\r\nConnection: close\r\n\r\nhello".to_vec(),
                b"HTTP/1.1 416 Range Not Satisfiable\r\nContent-Range: bytes */11\r\nContent-Length: 0\r\nConnection: close\r\n\r\n".to_vec(),
            ] {
                let (mut sock, _) = listener.accept().await.expect("accept");
                let mut buf = vec![0u8; 4096];
                let n = sock.read(&mut buf).await.expect("read req");
                captured.push(String::from_utf8_lossy(&buf[..n]).into_owned());
                sock.write_all(&response_bytes).await.expect("write resp");
            }
            captured
        });

        let cfg = sample_s3_config(&format!("http://{addr}"));
        let client = S3Client::new(cfg).expect("build S3Client");

        let partial = client
            .get_object_with_range(
                client.chat_bucket(),
                "chat/conv-1/att-2/clip.mp4",
                Some("bytes=0-4"),
            )
            .await
            .expect("206 range response");
        assert_eq!(partial.status, StatusCode::PARTIAL_CONTENT);
        assert_eq!(partial.content_length, Some(5));
        assert_eq!(partial.content_type.as_deref(), Some("video/mp4"));
        assert_eq!(partial.content_range.as_deref(), Some("bytes 0-4/11"));
        assert_eq!(partial.accept_ranges.as_deref(), Some("bytes"));
        let partial_bytes = to_bytes(partial.body, 1024).await.expect("read 206 body");
        assert_eq!(partial_bytes.as_ref(), b"hello");

        let unsatisfiable = client
            .get_object_with_range(
                client.chat_bucket(),
                "chat/conv-1/att-2/clip.mp4",
                Some("bytes=999-"),
            )
            .await;
        match unsatisfiable {
            Err(S3GetError::RangeNotSatisfiable { content_range }) => {
                assert_eq!(content_range.as_deref(), Some("bytes */11"));
            }
            Ok(_) => panic!("expected 416 RangeNotSatisfiable, got Ok"),
            Err(other) => panic!("expected 416 RangeNotSatisfiable, got {other:?}"),
        }

        let reqs = server.await.expect("server join");
        assert_eq!(reqs.len(), 2);
        let first_lower = reqs[0].to_ascii_lowercase();
        assert!(
            first_lower.contains("range: bytes=0-4"),
            "expected Range header forwarded to S3, got:\n{}",
            reqs[0]
        );
        assert!(
            first_lower.contains("signedheaders=host;x-amz-content-sha256;x-amz-date"),
            "SigV4 SignedHeaders must remain canonical host;x-amz-content-sha256;x-amz-date:\n{}",
            reqs[0]
        );
        assert!(
            reqs[1].to_ascii_lowercase().contains("range: bytes=999-"),
            "expected second Range header forwarded to S3, got:\n{}",
            reqs[1]
        );
    }
}
