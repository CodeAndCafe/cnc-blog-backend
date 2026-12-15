//! Shared PostgreSQL models, field-order-preserving JSON helpers, and UUID/slug utilities.

pub mod blog;
pub mod call;
pub mod chat;
pub mod comment;
pub mod cv;
pub mod interview;
pub mod notification;
pub mod post;
pub mod slug;
pub mod user;

use axum::http::StatusCode;
use chrono::{DateTime, SecondsFormat, Utc};
use serde_json::Value;
use uuid::Uuid;

use super::error::AppError;

/// Format a UTC `DateTime` identically to JS `Date.prototype.toISOString()` (`YYYY-MM-DDTHH:MM:SS.sssZ`).
pub fn format_js_iso(dt: DateTime<Utc>) -> String {
    dt.to_rfc3339_opts(SecondsFormat::Millis, true)
}

/// Convert a JS `f64` number into a `serde_json::Value` matching V8 `JSON.stringify`:
/// `NaN`/`±Infinity` -> `null`, `-0.0` -> `0`, integral safe ints -> `i64`.
pub fn js_f64_to_json(v: f64) -> Value {
    if !v.is_finite() {
        return Value::Null;
    }
    if v == 0.0 {
        return Value::from(0_i64);
    }
    if v.fract() == 0.0 && (-9_007_199_254_740_991.0..=9_007_199_254_740_991.0).contains(&v) {
        return Value::from(v as i64);
    }
    serde_json::Number::from_f64(v).map_or(Value::Null, Value::Number)
}

/// Generate a cryptographically random UUID v4 identifier for any database entity.
pub fn generate_uuid() -> Uuid {
    Uuid::new_v4()
}

/// Parse a canonical UUID string for entity path parameters or return `400 Bad Request`.
pub fn parse_uuid_id(raw: &str, model: &str) -> Result<Uuid, AppError> {
    Uuid::parse_str(raw.trim()).map_err(|_| {
        AppError::StatusMessage(
            StatusCode::BAD_REQUEST,
            format!("Invalid {model} UUID: {raw}"),
        )
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use axum::response::IntoResponse;

    #[test]
    fn generate_uuid_produces_unique_v4_identifiers() {
        let a = generate_uuid();
        let b = generate_uuid();
        assert_eq!(a.get_version_num(), 4);
        assert_eq!(b.get_version_num(), 4);
        assert_ne!(a, b);
    }

    #[test]
    fn parse_uuid_id_validates_uuids_and_rejects_non_uuids() {
        let parsed = parse_uuid_id("550e8400-e29b-41d4-a716-446655440000", "Blog").ok();
        assert_eq!(
            parsed.map(|u| u.to_string()).as_deref(),
            Some("550e8400-e29b-41d4-a716-446655440000")
        );
        let parsed_upper = parse_uuid_id("  550E8400-E29B-41D4-A716-4466554400AB ", "Blog").ok();
        assert_eq!(
            parsed_upper.map(|u| u.to_string()).as_deref(),
            Some("550e8400-e29b-41d4-a716-4466554400ab")
        );

        for invalid in ["1", "650000000000000000000001", "not-a-uuid", ""] {
            let err = parse_uuid_id(invalid, "Blog");
            assert!(err.is_err(), "expected error for {invalid}");
            if let Err(e) = err {
                assert_eq!(e.into_response().status(), StatusCode::BAD_REQUEST);
            }
        }
    }

    #[test]
    fn format_js_iso_preserves_millisecond_precision() {
        // Whole-second timestamp MUST retain `.000Z`!
        let dt_whole = DateTime::from_timestamp_millis(1_764_694_766_000);
        assert!(dt_whole.is_some());
        if let Some(dt) = dt_whole {
            assert_eq!(format_js_iso(dt), "2025-12-02T16:59:26.000Z");
        }

        let dt_ms = DateTime::from_timestamp_millis(1_764_694_766_123);
        assert!(dt_ms.is_some());
        if let Some(dt) = dt_ms {
            assert_eq!(format_js_iso(dt), "2025-12-02T16:59:26.123Z");
        }
    }

    #[test]
    fn js_f64_formats_special_numbers_like_v8() {
        assert_eq!(js_f64_to_json(f64::NAN), Value::Null);
        assert_eq!(js_f64_to_json(f64::INFINITY), Value::Null);
        assert_eq!(js_f64_to_json(f64::NEG_INFINITY), Value::Null);
        assert_eq!(js_f64_to_json(-0.0), Value::from(0));
        assert_eq!(
            serde_json::to_string(&js_f64_to_json(1.0)).ok().as_deref(),
            Some("1")
        );
        assert_eq!(
            serde_json::to_string(&js_f64_to_json(1.5)).ok().as_deref(),
            Some("1.5")
        );
    }
}
