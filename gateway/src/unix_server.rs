use std::{
    convert::Infallible, os::unix::fs::PermissionsExt, path::Path, sync::Arc, time::Duration,
};

use anyhow::{Context, Result};
use hyper::{
    Request, Response, StatusCode,
    body::Incoming,
    header::{CONTENT_LENGTH, LOCATION, UPGRADE},
    service::service_fn,
};
use hyper_util::rt::TokioIo;
use tokio::{net::UnixListener, sync::Semaphore, time::timeout};

use crate::{
    api,
    http_proxy::{ProxyBody, empty_response, json_response, proxy_request},
    state::AppState,
    websocket,
};

pub async fn run(state: Arc<AppState>) -> Result<()> {
    let socket_path = Path::new(&state.config.socket_path);
    if socket_path.exists() {
        std::fs::remove_file(socket_path).context("failed to remove stale gateway socket")?;
    }
    let listener = UnixListener::bind(socket_path).context("failed to bind gateway socket")?;
    std::fs::set_permissions(socket_path, std::fs::Permissions::from_mode(0o660))?;
    let semaphore = Arc::new(Semaphore::new(8));
    let mut shutdown = state.shutdown.subscribe();
    tracing::info!(
        "gateway listening on {} -> {}:{}",
        socket_path.display(),
        state.config.target_host,
        state.config.initial_port
    );

    loop {
        tokio::select! {
            _ = shutdown.changed() => break,
            accepted = listener.accept() => {
                let (stream, _) = accepted.context("gateway accept failed")?;
                let state = state.clone();
                let semaphore = semaphore.clone();
                tokio::spawn(async move {
                    let _permit = match semaphore.acquire().await {
                        Ok(permit) => permit,
                        Err(_) => return,
                    };
                    let io = TokioIo::new(stream);
                    let service = service_fn(move |req| handle(req, state.clone()));
                    let mut builder = hyper::server::conn::http1::Builder::new();
                    builder.keep_alive(true);
                    let connection = builder.serve_connection(io, service).with_upgrades();
                    let _ = timeout(Duration::from_secs(120), connection).await;
                });
            }
        }
    }

    if socket_path.exists() {
        std::fs::remove_file(socket_path).ok();
    }
    Ok(())
}

async fn handle(
    req: Request<Incoming>,
    state: Arc<AppState>,
) -> std::result::Result<Response<ProxyBody>, Infallible> {
    let path_and_query = req
        .uri()
        .path_and_query()
        .map(|value| value.as_str().to_string())
        .unwrap_or_else(|| "/".to_string());
    let (raw_path, query) = split_path_query(&path_and_query);

    if raw_path == state.config.prefix {
        return Ok(empty_response(
            301,
            vec![
                (
                    LOCATION.as_str().into(),
                    format!("{}/", state.config.prefix),
                ),
                (CONTENT_LENGTH.as_str().into(), "0".into()),
            ],
        ));
    }

    let path = match strip_prefix(raw_path, &state.config.prefix) {
        Some(path) => path,
        None => {
            return Ok(empty_response(
                404,
                vec![("Content-Type".into(), "text/plain".into())],
            ));
        }
    };

    let is_websocket = req
        .headers()
        .get(UPGRADE)
        .and_then(|value| value.to_str().ok())
        .map(|value| value.eq_ignore_ascii_case("websocket"))
        .unwrap_or(false);
    if is_websocket {
        return Ok(match websocket::handle(req, &state, path, query).await {
            Ok(response) => response,
            Err(error) => {
                tracing::warn!(%error, "WebSocket tunnel failed");
                empty_response(502, vec![("Content-Type".into(), "text/plain".into())])
            }
        });
    }

    if api::is_owned(path) {
        return Ok(api::handle_owned_api(req, &state, path, query).await);
    }

    if path == "/backend/ping" {
        return Ok(json_response(
            200,
            serde_json::json!({"success": true, "version": "pong"}),
        ));
    }

    match proxy_request(req, &state, path, query).await {
        Ok(response) => Ok(response),
        Err(error) => {
            tracing::warn!(%error, "proxy request failed");
            Ok(json_response(
                StatusCode::BAD_GATEWAY.as_u16(),
                serde_json::json!({"success": false, "error": error.to_string()}),
            ))
        }
    }
}

fn split_path_query(value: &str) -> (&str, Option<&str>) {
    match value.split_once('?') {
        Some((path, query)) => (path, Some(query)),
        None => (value, None),
    }
}

fn strip_prefix<'a>(path: &'a str, prefix: &str) -> Option<&'a str> {
    if path == prefix {
        return Some("/");
    }
    let rest = path.strip_prefix(prefix)?;
    if rest.starts_with('/') {
        Some(rest)
    } else {
        None
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn strips_prefix_and_query() {
        assert_eq!(
            split_path_query("/app/qbittorrent/api/v2/x?a=1"),
            ("/app/qbittorrent/api/v2/x", Some("a=1"))
        );
        assert_eq!(
            strip_prefix("/app/qbittorrent/api/v2/x", "/app/qbittorrent"),
            Some("/api/v2/x")
        );
        assert_eq!(
            strip_prefix("/app/qbittorrentish", "/app/qbittorrent"),
            None
        );
    }
}
