#![forbid(unsafe_code)]

mod units;

use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::process::ExitCode;

use axum::serve::ListenerExt;

fn parse_bind_addr() -> SocketAddr {
    let port = std::env::var("PORT")
        .ok()
        .filter(|v| !v.is_empty())
        .and_then(|p| p.parse::<u16>().ok())
        .unwrap_or(3001);
    let host_raw = std::env::var("HOST_NAME")
        .ok()
        .filter(|v| !v.is_empty())
        .unwrap_or_else(|| "0.0.0.0".to_string());
    let ip = if host_raw.eq_ignore_ascii_case("localhost") {
        IpAddr::V4(Ipv4Addr::LOCALHOST)
    } else {
        host_raw
            .parse::<IpAddr>()
            .unwrap_or(IpAddr::V4(Ipv4Addr::UNSPECIFIED))
    };
    SocketAddr::new(ip, port)
}

#[tokio::main]
async fn main() -> ExitCode {
    if std::env::args()
        .skip(1)
        .any(|arg| arg == "--version" || arg == "-V")
    {
        println!("cnc-blog-backend {}", env!("CARGO_PKG_VERSION"));
        return ExitCode::SUCCESS;
    }

    let _ = dotenvy::dotenv();
    units::init_tracing();

    let (app, realtime) = match units::init_router().await {
        Ok(parts) => parts,
        Err(err) => {
            eprintln!("Startup failed: {err}");
            return ExitCode::FAILURE;
        }
    };

    let addr = parse_bind_addr();
    let listener = match tokio::net::TcpListener::bind(addr).await {
        Ok(l) => l,
        Err(err) => {
            eprintln!("Failed to bind {addr}: {err}");
            return ExitCode::FAILURE;
        }
    };
    let listener = listener.tap_io(|tcp| {
        let _ = tcp.set_nodelay(true);
    });
    if let Err(err) = axum::serve(
        listener,
        app.into_make_service_with_connect_info::<SocketAddr>(),
    )
    .with_graceful_shutdown(async move {
        shutdown_signal().await;
        realtime.trigger_shutdown();
    })
    .await
    {
        eprintln!("Server error: {err}");
        return ExitCode::FAILURE;
    }
    ExitCode::SUCCESS
}

/// Ctrl-C or SIGTERM: stop taking requests and finish the open ones.
pub async fn shutdown_signal() {
    #[cfg(unix)]
    {
        match tokio::signal::unix::signal(tokio::signal::unix::SignalKind::terminate()) {
            Ok(mut term) => {
                tokio::select! {
                    _ = tokio::signal::ctrl_c() => {}
                    _ = term.recv() => {}
                }
            }
            Err(_) => {
                let _ = tokio::signal::ctrl_c().await;
            }
        }
    }
    #[cfg(not(unix))]
    {
        let _ = tokio::signal::ctrl_c().await;
    }
}
