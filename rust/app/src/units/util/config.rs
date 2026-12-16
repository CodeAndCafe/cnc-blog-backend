//! Environment configuration matching `cnc-blog-backend` `.env.example` and PostgreSQL defaults.

use std::fmt;
use std::path::PathBuf;

use util_rs::port::is_js_whitespace;

fn env_non_empty(key: &str) -> Option<String> {
    std::env::var(key).ok().filter(|v| !v.is_empty())
}

/// Rauthy OIDC client configuration (`https://sso.codeandcafe.com/auth/v1/.well-known/openid-configuration`).
#[derive(Clone)]
pub struct RauthyConfig {
    /// Issuer URL without trailing `/` (e.g. `https://sso.codeandcafe.com/auth/v1`).
    pub issuer_base: String,
    /// Canonical issuer URL with trailing `/` (matching Rauthy's `iss` claim).
    pub raw_issuer: String,
    pub authorization_url: String,
    pub token_url: String,
    pub userinfo_url: String,
    pub logout_url: String,
    pub client_id: String,
    pub client_secret: String,
    pub callback_url: Option<String>,
}

impl fmt::Debug for RauthyConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("RauthyConfig")
            .field("issuer_base", &self.issuer_base)
            .field("raw_issuer", &self.raw_issuer)
            .field("authorization_url", &self.authorization_url)
            .field("token_url", &self.token_url)
            .field("userinfo_url", &self.userinfo_url)
            .field("logout_url", &self.logout_url)
            .field("client_id", &self.client_id)
            .field("client_secret", &"[REDACTED]")
            .field("callback_url", &self.callback_url)
            .finish()
    }
}

/// LiveKit SFU video/audio calling configuration.
#[derive(Clone)]
pub struct LiveKitConfig {
    /// WebSocket server URL without trailing `/` (`ws://...` or `wss://...`).
    pub url: String,
    pub api_key: String,
    pub api_secret: String,
}

impl fmt::Debug for LiveKitConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("LiveKitConfig")
            .field("url", &self.url)
            .field("api_key", &self.api_key)
            .field("api_secret", &"[REDACTED]")
            .finish()
    }
}

/// Normalize and validate a LiveKit WebSocket URL (`ws://` or `wss://` with host, no trailing `/`).
pub fn normalize_livekit_url(raw: &str) -> Option<String> {
    let trimmed = raw.trim_matches(is_js_whitespace).trim_end_matches('/');
    if !(trimmed.starts_with("ws://") || trimmed.starts_with("wss://")) {
        return None;
    }
    let parsed = url::Url::parse(trimmed).ok()?;
    if !matches!(parsed.scheme(), "ws" | "wss") || !parsed.has_host() {
        return None;
    }
    Some(trimmed.to_string())
}

/// Normalize and validate an HTTP/HTTPS URL (`http://` or `https://` with host, no trailing `/`).
pub fn normalize_http_url(raw: &str) -> Option<String> {
    let trimmed = raw.trim_matches(is_js_whitespace).trim_end_matches('/');
    if !(trimmed.starts_with("http://") || trimmed.starts_with("https://")) {
        return None;
    }
    let parsed = url::Url::parse(trimmed).ok()?;
    if !matches!(parsed.scheme(), "http" | "https") || !parsed.has_host() {
        return None;
    }
    Some(trimmed.to_string())
}

/// SeaweedFS / S3-compatible object storage configuration (path-style addressing).
///
/// The 6 core env vars (`S3_ENDPOINT`, `S3_PUBLIC_URL`, `S3_BUCKET`, `S3_REGION`,
/// `S3_ACCESS_KEY_ID`, `S3_SECRET_ACCESS_KEY`) are required together when enabled.
/// Optional `S3_CHAT_BUCKET` overrides the bucket used for private chat attachments
/// and defaults to `S3_BUCKET` when unset or empty.
#[derive(Clone)]
pub struct S3Config {
    /// S3 API origin without trailing `/` (e.g. `https://s3.codeandcafe.com`).
    pub endpoint: String,
    /// Full public URL prefix including bucket path without trailing `/`
    /// (e.g. `https://s3.codeandcafe.com/cnc-blog`).
    pub public_url: String,
    /// Primary bucket for public blog/CV/avatar images (`blog/images/...`).
    pub bucket: String,
    /// Bucket for private chat attachments (`chat/{conversation_id}/{attachment_id}/...`);
    /// defaults to `bucket` when `S3_CHAT_BUCKET` is unset or empty.
    pub chat_bucket: String,
    /// AWS SigV4 signing region (e.g. `us-east-1`).
    pub region: String,
    pub access_key_id: String,
    pub secret_access_key: String,
}

impl fmt::Debug for S3Config {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("S3Config")
            .field("endpoint", &self.endpoint)
            .field("public_url", &self.public_url)
            .field("bucket", &self.bucket)
            .field("chat_bucket", &self.chat_bucket)
            .field("region", &self.region)
            .field("access_key_id", &self.access_key_id)
            .field("secret_access_key", &"[REDACTED]")
            .finish()
    }
}

/// Parse optional `S3Config` from a lookup closure. Returns `Some` only when all 6 core `S3_*`
/// variables are present and valid; `S3_CHAT_BUCKET` defaults to `S3_BUCKET` when unset or empty.
pub fn parse_s3_config<F>(lookup: F) -> Option<S3Config>
where
    F: Fn(&str) -> Option<String>,
{
    let trimmed_non_empty = |key: &str| {
        lookup(key).and_then(|v| {
            let t = v.trim_matches(is_js_whitespace);
            (!t.is_empty()).then(|| t.to_string())
        })
    };

    let endpoint = lookup("S3_ENDPOINT").and_then(|raw| normalize_http_url(&raw))?;
    let public_url = lookup("S3_PUBLIC_URL").and_then(|raw| normalize_http_url(&raw))?;
    let bucket = trimmed_non_empty("S3_BUCKET")?;
    let chat_bucket = trimmed_non_empty("S3_CHAT_BUCKET").unwrap_or_else(|| bucket.clone());
    let region = trimmed_non_empty("S3_REGION")?;
    let access_key_id = trimmed_non_empty("S3_ACCESS_KEY_ID")?;
    let secret_access_key = trimmed_non_empty("S3_SECRET_ACCESS_KEY")?;

    Some(S3Config {
        endpoint,
        public_url,
        bucket,
        chat_bucket,
        region,
        access_key_id,
        secret_access_key,
    })
}

/// Runtime application configuration loaded from process env + non-overriding `.env`.
#[derive(Clone)]
pub struct AppConfig {
    pub port: u16,
    pub host_name: String,
    pub database_url: String,
    pub access_token_secret: String,
    pub session_secret: String,
    pub is_production: bool,
    pub cors_origin: String,
    pub backend_url: Option<String>,
    pub app_url: String,
    pub images_dir: PathBuf,
    pub rauthy: Option<RauthyConfig>,
    pub livekit: Option<LiveKitConfig>,
    pub s3: Option<S3Config>,
}

impl fmt::Debug for AppConfig {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.debug_struct("AppConfig")
            .field("port", &self.port)
            .field("host_name", &self.host_name)
            .field("database_url", &"[REDACTED]")
            .field("access_token_secret", &"[REDACTED]")
            .field("session_secret", &"[REDACTED]")
            .field("is_production", &self.is_production)
            .field("cors_origin", &self.cors_origin)
            .field("backend_url", &self.backend_url)
            .field("app_url", &self.app_url)
            .field("images_dir", &self.images_dir)
            .field("rauthy", &self.rauthy)
            .field("livekit", &self.livekit)
            .field("s3", &self.s3)
            .finish()
    }
}

impl AppConfig {
    /// Load configuration from environment variables, falling back to `.env` without overriding
    /// variables already present in the process environment.
    pub fn from_env() -> Self {
        let _ = dotenvy::dotenv();

        let port = env_non_empty("PORT")
            .and_then(|v| v.parse::<u16>().ok())
            .unwrap_or(3001);
        let host_name = env_non_empty("HOST_NAME").unwrap_or_else(|| "0.0.0.0".to_string());
        let database_url = env_non_empty("DATABASE_URL")
            .or_else(|| env_non_empty("POSTGRES_URL"))
            .unwrap_or_else(|| {
                "postgres://cnc_blog:cnc_blog_pw@127.0.0.1:54329/cnc_blog".to_string()
            });
        let access_token_secret = env_non_empty("ACCESS_TOKEN_SECRET").unwrap_or_default();
        let session_secret =
            env_non_empty("SESSION_SECRET").unwrap_or_else(|| "default-session-secret".to_string());
        let is_production = env_non_empty("NODE_ENV").as_deref() == Some("production");
        let cors_origin =
            env_non_empty("CORS_ORIGIN").unwrap_or_else(|| "http://localhost:3000".to_string());
        let backend_url = env_non_empty("BACKEND_URL");
        let app_url = env_non_empty("APP_URL").unwrap_or_else(|| "undefined".to_string());
        let images_dir = env_non_empty("IMAGES_DIR")
            .map(PathBuf::from)
            .unwrap_or_else(|| PathBuf::from("src/images"));

        let rauthy = match (
            env_non_empty("RAUTHY_ISSUER"),
            env_non_empty("RAUTHY_CLIENT_ID"),
        ) {
            (Some(raw_issuer_in), Some(client_id)) => {
                let issuer_trimmed = raw_issuer_in
                    .trim_matches(is_js_whitespace)
                    .trim_end_matches('/');
                Some(RauthyConfig {
                    issuer_base: issuer_trimmed.to_string(),
                    raw_issuer: format!("{issuer_trimmed}/"),
                    authorization_url: format!("{issuer_trimmed}/oidc/authorize"),
                    token_url: format!("{issuer_trimmed}/oidc/token"),
                    userinfo_url: format!("{issuer_trimmed}/oidc/userinfo"),
                    logout_url: format!("{issuer_trimmed}/oidc/logout"),
                    client_id,
                    client_secret: env_non_empty("RAUTHY_CLIENT_SECRET").unwrap_or_default(),
                    callback_url: env_non_empty("RAUTHY_CALLBACK_URL"),
                })
            }
            _ => None,
        };

        let livekit = match (
            env_non_empty("LIVEKIT_URL").and_then(|raw| normalize_livekit_url(&raw)),
            env_non_empty("LIVEKIT_API_KEY").and_then(|v| {
                let t = v.trim_matches(is_js_whitespace);
                (!t.is_empty()).then(|| t.to_string())
            }),
            env_non_empty("LIVEKIT_API_SECRET").and_then(|v| {
                let t = v.trim_matches(is_js_whitespace);
                (!t.is_empty()).then(|| t.to_string())
            }),
        ) {
            (Some(url), Some(api_key), Some(api_secret)) => Some(LiveKitConfig {
                url,
                api_key,
                api_secret,
            }),
            _ => None,
        };

        let s3 = parse_s3_config(env_non_empty);

        Self {
            port,
            host_name,
            database_url,
            access_token_secret,
            session_secret,
            is_production,
            cors_origin,
            backend_url,
            app_url,
            images_dir,
            rauthy,
            livekit,
            s3,
        }
    }

    /// Load configuration and enforce strict explicit environment variables when `NODE_ENV=production`.
    /// Prevents hidden local defaults (`localhost`, dev Postgres, fallback secrets) from leaking into production.
    pub fn from_env_validated() -> Result<Self, String> {
        let _ = dotenvy::dotenv();
        Self::validate_production_lookup(env_non_empty)?;
        Ok(Self::from_env())
    }

    /// Resolve the canonical CDN base URL for shared sticker assets (no trailing `/`),
    /// deriving from `S3_PUBLIC_URL` when S3 is configured or falling back to the default CDN URL.
    pub fn sticker_base_url(&self) -> String {
        super::stickers::resolve_sticker_base_url(self.s3.as_ref().map(|s3| s3.public_url.as_str()))
    }

    fn validate_production_lookup<F>(lookup: F) -> Result<(), String>
    where
        F: Fn(&str) -> Option<String>,
    {
        let is_production = lookup("NODE_ENV").as_deref() == Some("production");
        if !is_production {
            return Ok(());
        }

        let mut missing: Vec<&'static str> = Vec::new();
        match lookup("PORT") {
            Some(ref port_raw) if port_raw.parse::<u16>().is_ok() => {}
            _ => missing.push("PORT"),
        }
        if lookup("HOST_NAME").is_none() {
            missing.push("HOST_NAME");
        }
        if lookup("DATABASE_URL").is_none() && lookup("POSTGRES_URL").is_none() {
            missing.push("DATABASE_URL");
        }
        if lookup("ACCESS_TOKEN_SECRET").is_none() {
            missing.push("ACCESS_TOKEN_SECRET");
        }
        if lookup("SESSION_SECRET").is_none() {
            missing.push("SESSION_SECRET");
        }
        if lookup("CORS_ORIGIN").is_none() {
            missing.push("CORS_ORIGIN");
        }
        if lookup("APP_URL").is_none() {
            missing.push("APP_URL");
        }
        if lookup("BACKEND_URL").is_none() {
            missing.push("BACKEND_URL");
        }
        if lookup("IMAGES_DIR").is_none() {
            missing.push("IMAGES_DIR");
        }

        let has_any_rauthy = lookup("RAUTHY_ISSUER").is_some()
            || lookup("RAUTHY_CLIENT_ID").is_some()
            || lookup("RAUTHY_CLIENT_SECRET").is_some()
            || lookup("RAUTHY_CALLBACK_URL").is_some();
        if has_any_rauthy {
            for key in [
                "RAUTHY_ISSUER",
                "RAUTHY_CLIENT_ID",
                "RAUTHY_CLIENT_SECRET",
                "RAUTHY_CALLBACK_URL",
            ] {
                if lookup(key).is_none() {
                    missing.push(key);
                }
            }
        }

        let has_any_livekit = lookup("LIVEKIT_URL").is_some()
            || lookup("LIVEKIT_API_KEY").is_some()
            || lookup("LIVEKIT_API_SECRET").is_some();
        if has_any_livekit {
            for key in ["LIVEKIT_URL", "LIVEKIT_API_KEY", "LIVEKIT_API_SECRET"] {
                let present =
                    lookup(key).is_some_and(|v| !v.trim_matches(is_js_whitespace).is_empty());
                if !present {
                    missing.push(key);
                }
            }
        }

        let has_any_s3 = [
            "S3_ENDPOINT",
            "S3_PUBLIC_URL",
            "S3_BUCKET",
            "S3_CHAT_BUCKET",
            "S3_REGION",
            "S3_ACCESS_KEY_ID",
            "S3_SECRET_ACCESS_KEY",
        ]
        .iter()
        .any(|key| lookup(key).is_some());
        if has_any_s3 {
            for key in [
                "S3_ENDPOINT",
                "S3_PUBLIC_URL",
                "S3_BUCKET",
                "S3_REGION",
                "S3_ACCESS_KEY_ID",
                "S3_SECRET_ACCESS_KEY",
            ] {
                let present =
                    lookup(key).is_some_and(|v| !v.trim_matches(is_js_whitespace).is_empty());
                if !present {
                    missing.push(key);
                }
            }
        }

        if !missing.is_empty() {
            return Err(format!(
                "NODE_ENV=production requires explicit environment variables (no hidden defaults): {}",
                missing.join(", ")
            ));
        }

        if let Some(raw_livekit_url) = lookup("LIVEKIT_URL")
            && normalize_livekit_url(&raw_livekit_url).is_none()
        {
            return Err(
                "LIVEKIT_URL must be a valid ws:// or wss:// WebSocket URL with a host".to_string(),
            );
        }

        if let Some(raw_s3_endpoint) = lookup("S3_ENDPOINT")
            && normalize_http_url(&raw_s3_endpoint).is_none()
        {
            return Err(
                "S3_ENDPOINT must be a valid http:// or https:// URL with a host".to_string(),
            );
        }

        if let Some(raw_s3_public_url) = lookup("S3_PUBLIC_URL")
            && normalize_http_url(&raw_s3_public_url).is_none()
        {
            return Err(
                "S3_PUBLIC_URL must be a valid http:// or https:// URL with a host".to_string(),
            );
        }

        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use std::collections::HashMap;

    use super::*;

    #[test]
    fn production_validation_rejects_missing_env_vars() {
        let mut env = HashMap::new();
        env.insert("NODE_ENV", "production");
        let err = AppConfig::validate_production_lookup(|k| env.get(k).map(|v| (*v).to_string()))
            .err()
            .unwrap_or_default();
        assert!(err.contains("PORT"));
        assert!(err.contains("DATABASE_URL"));
        assert!(err.contains("ACCESS_TOKEN_SECRET"));
        assert!(err.contains("CORS_ORIGIN"));
        assert!(err.contains("IMAGES_DIR"));
    }

    #[test]
    fn production_validation_rejects_partial_rauthy_config() {
        let env = HashMap::from([
            ("NODE_ENV", "production"),
            ("PORT", "3001"),
            ("HOST_NAME", "0.0.0.0"),
            ("DATABASE_URL", "postgres://postgres:pw@db:5432/postgres"),
            ("ACCESS_TOKEN_SECRET", "prod-jwt-secret"),
            ("SESSION_SECRET", "prod-session-secret"),
            ("CORS_ORIGIN", "https://codeandcafe.com"),
            ("APP_URL", "https://codeandcafe.com"),
            ("BACKEND_URL", "https://api.codeandcafe.com"),
            ("IMAGES_DIR", "/app/data/images"),
            ("RAUTHY_ISSUER", "https://sso.codeandcafe.com/auth/v1/"),
        ]);
        let err = AppConfig::validate_production_lookup(|k| env.get(k).map(|v| (*v).to_string()))
            .err()
            .unwrap_or_default();
        assert!(err.contains("RAUTHY_CLIENT_ID"));
        assert!(err.contains("RAUTHY_CLIENT_SECRET"));
        assert!(err.contains("RAUTHY_CALLBACK_URL"));
    }

    #[test]
    fn production_validation_accepts_complete_explicit_env() {
        let env = HashMap::from([
            ("NODE_ENV", "production"),
            ("PORT", "3001"),
            ("HOST_NAME", "0.0.0.0"),
            ("DATABASE_URL", "postgres://postgres:pw@db:5432/postgres"),
            ("ACCESS_TOKEN_SECRET", "prod-jwt-secret"),
            ("SESSION_SECRET", "prod-session-secret"),
            ("CORS_ORIGIN", "https://codeandcafe.com"),
            ("APP_URL", "https://codeandcafe.com"),
            ("BACKEND_URL", "https://api.codeandcafe.com"),
            ("IMAGES_DIR", "/app/data/images"),
            ("RAUTHY_ISSUER", "https://sso.codeandcafe.com/auth/v1/"),
            ("RAUTHY_CLIENT_ID", "cnc-blog"),
            ("RAUTHY_CLIENT_SECRET", "rauthy-secret"),
            (
                "RAUTHY_CALLBACK_URL",
                "https://api.codeandcafe.com/auth/rauthy/callback",
            ),
        ]);
        assert!(
            AppConfig::validate_production_lookup(|k| env.get(k).map(|v| (*v).to_string())).is_ok()
        );
    }

    #[test]
    fn debug_impls_redact_secrets_and_database_url() {
        let cfg = AppConfig {
            port: 3001,
            host_name: "0.0.0.0".to_string(),
            database_url: "postgres://admin:supersecretpw@db.example.com:5432/prod".to_string(),
            access_token_secret: "jwt-top-secret-value".to_string(),
            session_secret: "session-top-secret-value".to_string(),
            is_production: true,
            cors_origin: "https://blog.example.com".to_string(),
            backend_url: Some("https://api.example.com".to_string()),
            app_url: "https://blog.example.com".to_string(),
            images_dir: PathBuf::from("src/images"),
            rauthy: Some(RauthyConfig {
                issuer_base: "https://sso.example.com/auth/v1".to_string(),
                raw_issuer: "https://sso.example.com/auth/v1/".to_string(),
                authorization_url: "https://sso.example.com/auth/v1/oidc/authorize".to_string(),
                token_url: "https://sso.example.com/auth/v1/oidc/token".to_string(),
                userinfo_url: "https://sso.example.com/auth/v1/oidc/userinfo".to_string(),
                logout_url: "https://sso.example.com/auth/v1/oidc/logout".to_string(),
                client_id: "cnc-blog".to_string(),
                client_secret: "oidc-client-super-secret".to_string(),
                callback_url: Some("https://api.example.com/auth/rauthy/callback".to_string()),
            }),
            livekit: Some(LiveKitConfig {
                url: "wss://livekit.example.com".to_string(),
                api_key: "APILIVEKITKEY".to_string(),
                api_secret: "livekit-super-secret-value".to_string(),
            }),
            s3: Some(S3Config {
                endpoint: "https://s3.example.com".to_string(),
                public_url: "https://s3.example.com/cnc-blog".to_string(),
                bucket: "cnc-blog".to_string(),
                chat_bucket: "cnc-blog-chat".to_string(),
                region: "us-east-1".to_string(),
                access_key_id: "S3ACCESSKEY01".to_string(),
                secret_access_key: "s3-super-secret-value".to_string(),
            }),
        };

        let formatted = format!("{cfg:?}");
        assert!(formatted.contains("[REDACTED]"));
        assert!(!formatted.contains("supersecretpw"));
        assert!(!formatted.contains("jwt-top-secret-value"));
        assert!(!formatted.contains("session-top-secret-value"));
        assert!(!formatted.contains("oidc-client-super-secret"));
        assert!(!formatted.contains("livekit-super-secret-value"));
        assert!(!formatted.contains("s3-super-secret-value"));
        assert!(formatted.contains("cnc-blog"));
        assert!(formatted.contains("cnc-blog-chat"));
        assert!(formatted.contains("S3ACCESSKEY01"));
        assert!(formatted.contains("wss://livekit.example.com"));
        assert!(formatted.contains("APILIVEKITKEY"));
    }

    #[test]
    fn production_validation_enforces_complete_livekit_and_ws_scheme() {
        let base = HashMap::from([
            ("NODE_ENV", "production"),
            ("PORT", "3001"),
            ("HOST_NAME", "0.0.0.0"),
            ("DATABASE_URL", "postgres://postgres:pw@db:5432/postgres"),
            ("ACCESS_TOKEN_SECRET", "prod-jwt-secret"),
            ("SESSION_SECRET", "prod-session-secret"),
            ("CORS_ORIGIN", "https://codeandcafe.com"),
            ("APP_URL", "https://codeandcafe.com"),
            ("BACKEND_URL", "https://api.codeandcafe.com"),
            ("IMAGES_DIR", "/app/data/images"),
        ]);

        // Omitting all LiveKit vars is allowed in production.
        assert!(
            AppConfig::validate_production_lookup(|k| base.get(k).map(|v| (*v).to_string()))
                .is_ok()
        );

        // Partial LiveKit config must be rejected.
        let mut partial = base.clone();
        partial.insert("LIVEKIT_URL", "wss://livekit.codeandcafe.com/");
        let partial_err =
            AppConfig::validate_production_lookup(|k| partial.get(k).map(|v| (*v).to_string()))
                .err()
                .unwrap_or_default();
        assert!(partial_err.contains("LIVEKIT_API_KEY"));
        assert!(partial_err.contains("LIVEKIT_API_SECRET"));

        // Non-WebSocket scheme must be rejected.
        let mut bad_scheme = base.clone();
        bad_scheme.insert("LIVEKIT_URL", "https://livekit.codeandcafe.com");
        bad_scheme.insert("LIVEKIT_API_KEY", "APIKey123");
        bad_scheme.insert("LIVEKIT_API_SECRET", "APISecret456");
        let scheme_err =
            AppConfig::validate_production_lookup(|k| bad_scheme.get(k).map(|v| (*v).to_string()))
                .err()
                .unwrap_or_default();
        assert!(scheme_err.contains("ws://") || scheme_err.contains("wss://"));

        // Complete config with ws:// or wss:// passes.
        for valid_url in [
            "ws://127.0.0.1:7880/",
            "wss://livekit.codeandcafe.com",
            "wss://livekit.codeandcafe.com/",
        ] {
            let mut complete = base.clone();
            complete.insert("LIVEKIT_URL", valid_url);
            complete.insert("LIVEKIT_API_KEY", "APIKey123");
            complete.insert("LIVEKIT_API_SECRET", "APISecret456");
            assert!(
                AppConfig::validate_production_lookup(|k| complete
                    .get(k)
                    .map(|v| (*v).to_string()))
                .is_ok(),
                "expected {valid_url} to be accepted"
            );
        }

        // URL normalization trims whitespace and trailing slashes.
        assert_eq!(
            normalize_livekit_url("  wss://livekit.codeandcafe.com///  ").as_deref(),
            Some("wss://livekit.codeandcafe.com")
        );
        assert_eq!(
            normalize_livekit_url("ws://localhost:7880/").as_deref(),
            Some("ws://localhost:7880")
        );
        assert!(normalize_livekit_url("https://livekit.codeandcafe.com").is_none());
        assert!(normalize_livekit_url("ws://").is_none());
    }

    #[test]
    fn production_validation_and_parsing_enforce_s3_contract_and_chat_bucket_default() {
        let base = HashMap::from([
            ("NODE_ENV", "production"),
            ("PORT", "3001"),
            ("HOST_NAME", "0.0.0.0"),
            ("DATABASE_URL", "postgres://postgres:pw@db:5432/postgres"),
            ("ACCESS_TOKEN_SECRET", "prod-jwt-secret"),
            ("SESSION_SECRET", "prod-session-secret"),
            ("CORS_ORIGIN", "https://codeandcafe.com"),
            ("APP_URL", "https://codeandcafe.com"),
            ("BACKEND_URL", "https://api.codeandcafe.com"),
            ("IMAGES_DIR", "/app/data/images"),
        ]);

        // Omitting all S3_* vars is allowed in production.
        assert!(
            AppConfig::validate_production_lookup(|k| base.get(k).map(|v| (*v).to_string()))
                .is_ok()
        );
        assert!(parse_s3_config(|k| base.get(k).map(|v| (*v).to_string())).is_none());

        // Setting any subset of S3_* vars fails closed in production.
        let mut partial = base.clone();
        partial.insert("S3_ENDPOINT", "https://s3.codeandcafe.com/");
        let partial_err =
            AppConfig::validate_production_lookup(|k| partial.get(k).map(|v| (*v).to_string()))
                .err()
                .unwrap_or_default();
        for key in [
            "S3_PUBLIC_URL",
            "S3_BUCKET",
            "S3_REGION",
            "S3_ACCESS_KEY_ID",
            "S3_SECRET_ACCESS_KEY",
        ] {
            assert!(
                partial_err.contains(key),
                "expected missing {key} in {partial_err}"
            );
        }

        // Complete 6 core vars without S3_CHAT_BUCKET passes and defaults chat_bucket to bucket.
        let mut complete = base.clone();
        complete.insert("S3_ENDPOINT", "  https://s3.codeandcafe.com///  ");
        complete.insert("S3_PUBLIC_URL", "https://s3.codeandcafe.com/cnc-blog/");
        complete.insert("S3_BUCKET", "cnc-blog");
        complete.insert("S3_REGION", "us-east-1");
        complete.insert("S3_ACCESS_KEY_ID", "access-key");
        complete.insert("S3_SECRET_ACCESS_KEY", "secret-key");
        assert!(
            AppConfig::validate_production_lookup(|k| complete.get(k).map(|v| (*v).to_string()))
                .is_ok()
        );
        let parsed = parse_s3_config(|k| complete.get(k).map(|v| (*v).to_string()))
            .expect("expected valid S3Config");
        assert_eq!(parsed.endpoint, "https://s3.codeandcafe.com");
        assert_eq!(parsed.public_url, "https://s3.codeandcafe.com/cnc-blog");
        assert_eq!(parsed.bucket, "cnc-blog");
        assert_eq!(parsed.chat_bucket, "cnc-blog");

        // Optional S3_CHAT_BUCKET overrides chat_bucket when set and non-empty.
        let mut with_chat_bucket = complete.clone();
        with_chat_bucket.insert("S3_CHAT_BUCKET", "  cnc-blog-chat  ");
        assert!(
            AppConfig::validate_production_lookup(|k| with_chat_bucket
                .get(k)
                .map(|v| (*v).to_string()))
            .is_ok()
        );
        let parsed_split = parse_s3_config(|k| with_chat_bucket.get(k).map(|v| (*v).to_string()))
            .expect("expected valid split-bucket S3Config");
        assert_eq!(parsed_split.bucket, "cnc-blog");
        assert_eq!(parsed_split.chat_bucket, "cnc-blog-chat");

        // Invalid S3_ENDPOINT or S3_PUBLIC_URL schemes are rejected.
        let mut bad_endpoint = complete.clone();
        bad_endpoint.insert("S3_ENDPOINT", "ftp://s3.codeandcafe.com");
        let ep_err = AppConfig::validate_production_lookup(|k| {
            bad_endpoint.get(k).map(|v| (*v).to_string())
        })
        .err()
        .unwrap_or_default();
        assert!(ep_err.contains("S3_ENDPOINT"));

        let mut bad_public = complete.clone();
        bad_public.insert("S3_PUBLIC_URL", "https://");
        let pub_err =
            AppConfig::validate_production_lookup(|k| bad_public.get(k).map(|v| (*v).to_string()))
                .err()
                .unwrap_or_default();
        assert!(pub_err.contains("S3_PUBLIC_URL"));
    }
}
