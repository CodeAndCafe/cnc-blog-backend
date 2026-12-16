//! Shared `AppState` and eager startup initialization for the pure Rust application.

use std::path::PathBuf;
use std::sync::Arc;
use std::time::{Duration, Instant};

use axum::extract::FromRef;
use axum_extra::extract::cookie::Key;
use sha2::{Digest, Sha256};

use super::config::AppConfig;
use super::db::{self, PgPool};
use super::presence::PresenceHub;
use super::realtime::RealtimeHub;
use super::s3::S3Client;
use super::stickers::StickerRateLimiter;

/// Shared application state injected into every Axum handler.
#[derive(Clone)]
pub struct AppState {
    pub config: Arc<AppConfig>,
    pub db: PgPool,
    pub http_client: oidc_http::Client,
    pub cookie_key: Key,
    pub start_time: Instant,
    pub images_dir: PathBuf,
    pub realtime: RealtimeHub,
    pub presence: PresenceHub,
    pub s3: Option<S3Client>,
    pub sticker_rate_limiter: StickerRateLimiter,
}

impl FromRef<AppState> for Key {
    fn from_ref(state: &AppState) -> Self {
        state.cookie_key.clone()
    }
}

/// Derive a 64-byte `cookie::Key` from an arbitrarily short `SESSION_SECRET` (default is 22 bytes).
pub fn derive_cookie_key(session_secret: &str) -> Key {
    let digest = Sha256::digest(session_secret.as_bytes());
    Key::derive_from(&digest)
}

/// Build the Rauthy OIDC HTTP client with redirects disabled and a 15-second timeout.
pub fn build_oidc_http_client() -> Result<oidc_http::Client, String> {
    let _ = rustls::crypto::ring::default_provider().install_default();
    oidc_http::Client::builder()
        .redirect(oidc_http::redirect::Policy::none())
        .timeout(Duration::from_secs(15))
        .build()
        .map_err(|e| format!("failed to build OIDC HTTP client: {e}"))
}

/// Initialize the global `tracing_subscriber` once (idempotent).
pub fn init_tracing() {
    let _ = tracing_subscriber::fmt()
        .with_env_filter(
            tracing_subscriber::EnvFilter::try_from_default_env()
                .unwrap_or_else(|_| tracing_subscriber::EnvFilter::new("info")),
        )
        .try_init();
}

/// Initialize tracing, create `images_dir`, connect PostgreSQL (health check + schema), and build `AppState`.
pub async fn build_state_with_config(config: AppConfig) -> Result<AppState, String> {
    init_tracing();

    let config = Arc::new(config);
    tokio::fs::create_dir_all(&config.images_dir)
        .await
        .map_err(|e| format!("failed to create images directory: {e}"))?;

    let database = db::connect_db(&config)
        .await
        .map_err(|e| format!("failed to connect to PostgreSQL: {e}"))?;

    let http_client = build_oidc_http_client()?;
    let s3 = match &config.s3 {
        Some(s3_cfg) => Some(S3Client::new(s3_cfg.clone())?),
        None => None,
    };

    let cookie_key = derive_cookie_key(&config.session_secret);
    let images_dir = config.images_dir.clone();

    Ok(AppState {
        config,
        db: database,
        http_client,
        cookie_key,
        start_time: Instant::now(),
        images_dir,
        realtime: RealtimeHub::new(),
        presence: PresenceHub::new(),
        s3,
        sticker_rate_limiter: StickerRateLimiter::new(),
    })
}

/// Initialize tracing, load & validate env config, create `images_dir`, connect PostgreSQL, and build `AppState`.
pub async fn build_state() -> Result<AppState, String> {
    let config = AppConfig::from_env_validated()?;
    build_state_with_config(config).await
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn derive_cookie_key_handles_short_default_secret() {
        // Default "default-session-secret" is 22 bytes; SHA-256 derivation must not panic.
        let _key = derive_cookie_key("default-session-secret");
    }

    #[test]
    fn build_oidc_http_client_succeeds_with_ring_provider() {
        assert!(build_oidc_http_client().is_ok());
    }

    #[tokio::test]
    async fn build_state_fails_fast_on_unreachable_postgres() {
        let cfg = AppConfig {
            port: 3001,
            host_name: "127.0.0.1".to_string(),
            database_url: "postgres://postgres:postgres@127.0.0.1:1/test?connect_timeout=1"
                .to_string(),
            access_token_secret: "test-secret".to_string(),
            session_secret: "test-session".to_string(),
            is_production: false,
            cors_origin: "http://localhost:3000".to_string(),
            backend_url: None,
            app_url: "http://localhost:3000".to_string(),
            images_dir: std::env::temp_dir().join("cnc_blog_test_failfast_images"),
            rauthy: None,
            livekit: None,
            s3: None,
        };
        let err = build_state_with_config(cfg).await.err();
        assert!(
            err.as_deref()
                .is_some_and(|msg| msg.contains("failed to connect to PostgreSQL")),
            "expected PostgreSQL connection error, got {err:?}"
        );
    }
}
