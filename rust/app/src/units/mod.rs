//! Standalone pure Rust entry router (lifted by `rust-anything app lift`).

use axum::Router;
use axum::extract::Request;

mod util;

/// Initialize global tracing subscriber (idempotent).
pub fn init_tracing() {
    util::state::init_tracing();
}

/// Eagerly bootstrap application state (DB connect/ping/indexes, `images_dir`) and build the root router.
pub async fn init_router() -> Result<Router, String> {
    let app = util::init_express_app().await?;
    Ok(Router::new().fallback(move |req: Request| {
        let app = app.clone();
        async move { app.call(req).await }
    }))
}
