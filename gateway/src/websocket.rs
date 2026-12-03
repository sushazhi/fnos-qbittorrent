use std::time::Duration;

use anyhow::{Context, Result};
use base64::Engine;
use bytes::Bytes;
use http_body_util::{BodyExt, Empty};
use hyper::{
    Request, Response, StatusCode,
    body::Incoming,
    header::{SEC_WEBSOCKET_KEY, SEC_WEBSOCKET_PROTOCOL, SEC_WEBSOCKET_VERSION},
};
use hyper_util::rt::TokioIo;
use sha1::{Digest, Sha1};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt, copy_bidirectional},
    net::TcpStream,
    time::timeout,
};

use crate::{
    http_proxy::{BoxError, ProxyBody, empty_response},
    state::AppState,
};

pub async fn handle(
    mut req: Request<Incoming>,
    state: &AppState,
    path: &str,
    query: Option<&str>,
) -> Result<Response<ProxyBody>> {
    let port = state.refresh_port().await;
    let key = req
        .headers()
        .get(SEC_WEBSOCKET_KEY)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_string();
    let version = req
        .headers()
        .get(SEC_WEBSOCKET_VERSION)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("13")
        .to_string();
    let protocol = req
        .headers()
        .get(SEC_WEBSOCKET_PROTOCOL)
        .and_then(|v| v.to_str().ok())
        .map(str::to_string);
    let target_path = match query {
        Some(query) => format!("{path}?{query}"),
        None => path.to_string(),
    };

    let mut upstream = TcpStream::connect(("127.0.0.1", port))
        .await
        .context("WebSocket upstream connect failed")?;
    upstream.set_nodelay(true).ok();

    let backend_url = format!("http://127.0.0.1:{port}");
    let mut request = format!(
        "GET {target_path} HTTP/1.1\r\nHost: 127.0.0.1:{port}\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: {version}\r\nOrigin: {backend_url}\r\n"
    );
    if !key.is_empty() {
        request.push_str(&format!("Sec-WebSocket-Key: {key}\r\n"));
    }
    if let Some(protocol) = &protocol {
        request.push_str(&format!("Sec-WebSocket-Protocol: {protocol}\r\n"));
    }
    for (name, value) in req.headers() {
        let lower = name.as_str().to_ascii_lowercase();
        if matches!(
            lower.as_str(),
            "host"
                | "connection"
                | "upgrade"
                | "sec-websocket-key"
                | "sec-websocket-version"
                | "sec-websocket-protocol"
                | "origin"
                | "cookie"
        ) {
            continue;
        }
        if let Ok(value) = value.to_str() {
            request.push_str(&format!("{name}: {value}\r\n"));
        }
    }
    request.push_str("\r\n");
    let on_upgrade = hyper::upgrade::on(&mut req);
    upstream.write_all(request.as_bytes()).await?;

    let response = read_http_headers(&mut upstream).await?;
    let status = response
        .lines()
        .next()
        .and_then(|line| line.split_whitespace().nth(1))
        .and_then(|code| code.parse::<u16>().ok())
        .unwrap_or(502);
    if status != 101 {
        return Ok(empty_response(
            status,
            vec![("Content-Type".into(), "text/plain; charset=utf-8".into())],
        ));
    }

    let accept = websocket_accept(&key);
    let mut headers: Vec<(String, String)> = vec![
        ("Connection".into(), "Upgrade".into()),
        ("Upgrade".into(), "websocket".into()),
        ("Sec-WebSocket-Accept".into(), accept),
    ];
    if let Some(protocol) = protocol {
        headers.push(("Sec-WebSocket-Protocol".into(), protocol));
    }

    tokio::spawn(async move {
        match on_upgrade.await {
            Ok(upgraded) => {
                let mut client = TokioIo::new(upgraded);
                if let Err(error) = copy_bidirectional(&mut client, &mut upstream).await {
                    tracing::debug!(%error, "WebSocket tunnel closed");
                }
            }
            Err(error) => tracing::warn!(%error, "WebSocket upgrade failed"),
        }
    });

    let body = Empty::<Bytes>::new()
        .map_err(|_| -> BoxError { Box::new(std::io::Error::other("infallible body error")) })
        .boxed();
    let mut response = Response::builder()
        .status(StatusCode::SWITCHING_PROTOCOLS)
        .body(body)
        .context("failed to build WebSocket response")?;
    for (key, value) in headers {
        response.headers_mut().insert(
            hyper::header::HeaderName::from_bytes(key.as_bytes()).expect("valid header"),
            hyper::header::HeaderValue::from_str(&value).expect("valid header value"),
        );
    }
    Ok(response)
}

async fn read_http_headers(stream: &mut TcpStream) -> Result<String> {
    let mut data = Vec::new();
    let mut byte = [0u8; 1];
    while data.len() < 64 * 1024 {
        timeout(Duration::from_secs(10), stream.read_exact(&mut byte))
            .await
            .context("WebSocket header timeout")??;
        data.push(byte[0]);
        if data.ends_with(b"\r\n\r\n") {
            return Ok(String::from_utf8_lossy(&data).into_owned());
        }
    }
    anyhow::bail!("WebSocket response headers too large")
}

fn websocket_accept(key: &str) -> String {
    let mut hasher = Sha1::new();
    hasher.update(key.as_bytes());
    hasher.update(b"258EAFA5-E914-47DA-95CA-C5AB0DC85B11");
    base64::engine::general_purpose::STANDARD.encode(hasher.finalize())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn computes_websocket_accept() {
        assert_eq!(
            websocket_accept("dGhlIHNhbXBsZSBub25jZQ=="),
            "s3pPLMBiTxaQ9kYGzzhZRbK+xOo="
        );
    }
}
