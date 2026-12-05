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
        }
    }

    /// Load configuration and enforce strict explicit environment variables when `NODE_ENV=production`.
    /// Prevents hidden local defaults (`localhost`, dev Postgres, fallback secrets) from leaking into production.
    pub fn from_env_validated() -> Result<Self, String> {
        let _ = dotenvy::dotenv();
        Self::validate_production_lookup(env_non_empty)?;
        Ok(Self::from_env())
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

        if !missing.is_empty() {
            return Err(format!(
                "NODE_ENV=production requires explicit environment variables (no hidden defaults): {}",
                missing.join(", ")
            ));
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
        };

        let formatted = format!("{cfg:?}");
        assert!(formatted.contains("[REDACTED]"));
        assert!(!formatted.contains("supersecretpw"));
        assert!(!formatted.contains("jwt-top-secret-value"));
        assert!(!formatted.contains("session-top-secret-value"));
        assert!(!formatted.contains("oidc-client-super-secret"));
        assert!(formatted.contains("cnc-blog"));
    }
}
