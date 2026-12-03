// Copyright (C) 2024-2026 yukihana
// SPDX-License-Identifier: GPL-2.0
//! Streamable HTTP transport for the qBittorrent MCP server.
//!
//! The listener deliberately does not implement sessions or server-initiated SSE
//! (the Python implementation does not either). Clients POST JSON-RPC messages
//! to `/mcp`; notifications and batches containing only notifications get `202`.

use std::convert::Infallible;
use std::future::Future;
use std::net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use anyhow::{Context, Result};
use bytes::Bytes;
use http_body_util::combinators::BoxBody;
use http_body_util::{BodyExt, Full, LengthLimitError, Limited};
use hyper::body::Incoming;
use hyper::server::conn::http1;
use hyper::service::service_fn;
use hyper::{Method, Request, Response, StatusCode, header};
use hyper_util::rt::TokioIo;
use serde_json::{Map, Value, json};
use subtle::ConstantTimeEq;
use tokio::net::TcpListener;
use tokio::sync::Semaphore;
use tokio::task::JoinSet;
use tokio_util::sync::CancellationToken;

const MAX_BODY_BYTES: usize = 1024 * 1024;
const MAX_WORKERS: usize = 32;
const REQUEST_TIMEOUT: Duration = Duration::from_secs(15);
const QBT_TIMEOUT: Duration = Duration::from_secs(15);
const SUPPORTED_PROTOCOL_VERSIONS: [&str; 2] = ["2025-03-26", "2025-06-18"];
const API_PREFIX: &str = "/api/v2/";

/// Runtime settings supplied by the gateway's lifecycle code.
#[derive(Clone, Debug)]
pub struct McpRuntimeConfig {
    /// TCP port for the MCP HTTP listener (it listens on `0.0.0.0`).
    pub port: u16,
    /// qBittorrent WebUI port on the loopback interface.
    pub webui_port: u16,
    /// qBittorrent configuration containing `WebUI\WebAPIKey` / `WebUI\APIKey`.
    pub config_path: PathBuf,
    /// Explicit administrator opt-in for destructive operations.
    pub allow_dangerous: bool,
}

/// Start the MCP server and serve until `shutdown` resolves.
///
/// A maximum of 32 connections (including idle keep-alive connections) are
/// admitted. Each connection, including body upload and qBittorrent calls, has a
/// 15 second deadline. Shutdown stops accepting new connections and cancels
/// in-flight requests rather than leaving background tasks behind.
pub async fn run(
    config: McpRuntimeConfig,
    shutdown: impl Future<Output = ()> + Send + 'static,
) -> Result<()> {
    let listener = TcpListener::bind((Ipv4Addr::UNSPECIFIED, config.port))
        .await
        .with_context(|| format!("cannot bind MCP listener on 0.0.0.0:{}", config.port))?;
    serve(listener, config, shutdown).await
}

async fn serve(
    listener: TcpListener,
    config: McpRuntimeConfig,
    shutdown: impl Future<Output = ()> + Send + 'static,
) -> Result<()> {
    let state = Arc::new(ServerState::new(config));
    let workers = Arc::new(Semaphore::new(MAX_WORKERS));
    let cancel = CancellationToken::new();
    let mut tasks = JoinSet::new();
    let mut shutdown = std::pin::pin!(shutdown);

    tracing::info!(
        port = listener.local_addr()?.port(),
        webui_port = state.config.webui_port,
        allow_dangerous = state.config.allow_dangerous,
        "MCP Streamable HTTP listener started"
    );

    loop {
        tokio::select! {
            biased;
            _ = &mut shutdown => break,
            result = listener.accept() => {
                let (stream, remote) = match result {
                    Ok(connection) => connection,
                    Err(error) => return Err(error).context("MCP accept failed"),
                };
                // try_acquire keeps saturation from creating an unbounded queue
                // of connections. The reference rejects excess work with 503.
                let permit = match Arc::clone(&workers).try_acquire_owned() {
                    Ok(permit) => permit,
                    Err(_) => {
                        let mut stream = stream;
                        let response = concat!(
                            "HTTP/1.1 503 Service Unavailable\r\n",
                            "Content-Length: 0\r\n",
                            "Connection: close\r\n",
                            "Retry-After: 1\r\n\r\n"
                        );
                        let _ = tokio::io::AsyncWriteExt::write_all(&mut stream, response.as_bytes()).await;
                        continue;
                    }
                };
                stream.set_nodelay(true).ok();
                let state = Arc::clone(&state);
                let cancel = cancel.clone();
                tasks.spawn(async move {
                    let _permit = permit;
                    let io = TokioIo::new(stream);
                    let service = service_fn(move |request| {
                        handle_request(request, remote, Arc::clone(&state))
                    });
                    let connection = http1::Builder::new()
                        .keep_alive(true)
                        .max_buf_size(64 * 1024)
                        .serve_connection(io, service);
                    tokio::select! {
                        _ = cancel.cancelled() => {}
                        result = tokio::time::timeout(REQUEST_TIMEOUT, connection) => {
                            if let Ok(Err(error)) = result {
                                tracing::debug!(%error, "MCP connection closed with error");
                            }
                        }
                    }
                });
            }
        }
    }

    cancel.cancel();
    while tasks.join_next().await.is_some() {}
    Ok(())
}

struct ServerState {
    config: McpRuntimeConfig,
    key_cache: Mutex<KeyCache>,
    qbt: reqwest::Client,
}

struct KeyCache {
    // None means "not cached"; in particular a missing/unreadable file is
    // retried, so creating or rotating a key does not require a restart.
    fingerprint: Option<(SystemTime, u64)>,
    key: String,
}

impl ServerState {
    fn new(config: McpRuntimeConfig) -> Self {
        let qbt = reqwest::Client::builder()
            .no_proxy()
            .redirect(reqwest::redirect::Policy::none())
            .timeout(QBT_TIMEOUT)
            .connect_timeout(QBT_TIMEOUT)
            .build()
            .expect("building the qBittorrent HTTP client cannot fail");
        Self {
            config,
            key_cache: Mutex::new(KeyCache {
                fingerprint: None,
                key: String::new(),
            }),
            qbt,
        }
    }

    fn api_key(&self) -> String {
        let fingerprint = config_fingerprint(&self.config.config_path);
        let mut cache = self.key_cache.lock().unwrap_or_else(|e| e.into_inner());
        if cache.fingerprint == fingerprint && fingerprint.is_some() {
            return cache.key.clone();
        }
        let key = match fingerprint {
            Some(_) => std::fs::read_to_string(&self.config.config_path)
                .map(|text| parse_config_api_key(&text))
                .unwrap_or_default(),
            None => String::new(),
        };
        cache.key = key.clone();
        cache.fingerprint = fingerprint;
        key
    }
}

struct QbtResponse {
    status: u16,
    data: Value,
}

fn config_fingerprint(path: &Path) -> Option<(SystemTime, u64)> {
    let metadata = std::fs::metadata(path).ok()?;
    if !metadata.is_file() {
        return None;
    }
    Some((metadata.modified().ok()?, metadata.len()))
}

/// Parse either the current `[WebUI] APIKey=...` spelling or the legacy
/// `WebUI\WebAPIKey=...` / `WebUI\APIKey=...` spelling.
fn parse_config_api_key(text: &str) -> String {
    let mut in_webui = false;
    let mut legacy = String::new();
    let mut section_key = String::new();
    for raw_line in text.lines() {
        let line = raw_line.trim();
        if line.starts_with('[') && line.ends_with(']') {
            in_webui = line[1..line.len() - 1].trim().eq_ignore_ascii_case("WebUI");
            continue;
        }
        if in_webui {
            let (name, value) = match line.split_once('=') {
                Some(parts) => parts,
                None => continue,
            };
            if name.trim().eq_ignore_ascii_case("WebAPIKey")
                || name.trim().eq_ignore_ascii_case("APIKey")
            {
                section_key = value.trim().to_owned();
            }
        }
        if let Some((name, value)) = line.split_once('=')
            && (name.trim().eq_ignore_ascii_case("WebUI\\WebAPIKey")
                || name.trim().eq_ignore_ascii_case("WebUI\\APIKey"))
        {
            legacy = value.trim().to_owned();
        }
    }
    if !section_key.is_empty() {
        section_key
    } else {
        legacy
    }
}

/// Compare keys without leaking their contents through a timing side channel.
fn key_matches(expected: &str, supplied: &str) -> bool {
    if expected.is_empty() || supplied.is_empty() {
        return false;
    }
    let equal_length = expected.len() == supplied.len();
    let expected = expected.as_bytes();
    let supplied = supplied.as_bytes();
    let length = expected.len().max(supplied.len());
    let mut left = vec![0u8; length];
    let mut right = vec![0u8; length];
    left[..expected.len()].copy_from_slice(expected);
    right[..supplied.len()].copy_from_slice(supplied);
    bool::from(left.ct_eq(&right)) & equal_length
}

fn supplied_api_key(headers: &header::HeaderMap) -> String {
    let mut supplied = headers
        .get("x-api-key")
        .and_then(|v| v.to_str().ok())
        .unwrap_or_default()
        .trim()
        .to_owned();
    if supplied.is_empty()
        && let Some(auth) = headers
            .get(header::AUTHORIZATION)
            .and_then(|v| v.to_str().ok())
        && auth.len() >= 7
        && auth[..7].eq_ignore_ascii_case("bearer ")
    {
        supplied = auth[7..].trim().to_owned();
    }
    supplied
}

fn is_loopback(remote: SocketAddr) -> bool {
    match remote.ip() {
        IpAddr::V4(ip) => ip == Ipv4Addr::LOCALHOST || ip.is_unspecified(),
        IpAddr::V6(ip) => ip == Ipv6Addr::LOCALHOST || ip.is_unspecified(),
    }
}

fn check_auth(state: &ServerState, remote: SocketAddr, headers: &header::HeaderMap) -> bool {
    let expected = state.api_key();
    if !expected.is_empty() {
        key_matches(&expected, &supplied_api_key(headers))
    } else {
        is_loopback(remote)
    }
}

type ResponseBody = BoxBody<Bytes, Infallible>;

fn response(status: StatusCode, body: Value) -> Response<ResponseBody> {
    let data = serde_json::to_vec(&body).unwrap_or_else(|_| b"{}".to_vec());
    Response::builder()
        .status(status)
        .header(header::CONTENT_TYPE, "application/json; charset=utf-8")
        .header(header::ACCESS_CONTROL_ALLOW_ORIGIN, "*")
        .header(header::CACHE_CONTROL, "no-store")
        .body(Full::new(Bytes::from(data)).boxed())
        .expect("building an HTTP response cannot fail")
}

fn empty_response(status: StatusCode) -> Response<ResponseBody> {
    Response::builder()
        .status(status)
        .header(header::CONTENT_LENGTH, 0)
        .header(header::ACCESS_CONTROL_ALLOW_ORIGIN, "*")
        .body(Full::new(Bytes::new()).boxed())
        .expect("building an HTTP response cannot fail")
}

fn rpc_error(status: StatusCode, code: i64, message: impl Into<String>) -> Response<ResponseBody> {
    response(
        status,
        json!({
            "jsonrpc": "2.0",
            "id": Value::Null,
            "error": {"code": code, "message": message.into()},
        }),
    )
}

async fn handle_request(
    request: Request<Incoming>,
    remote: SocketAddr,
    state: Arc<ServerState>,
) -> std::result::Result<Response<ResponseBody>, Infallible> {
    let path = request.uri().path();
    if request.method() == Method::OPTIONS {
        let mut response = empty_response(StatusCode::NO_CONTENT);
        response.headers_mut().insert(
            header::ACCESS_CONTROL_ALLOW_METHODS,
            header::HeaderValue::from_static("POST, OPTIONS"),
        );
        response.headers_mut().insert(
            header::ACCESS_CONTROL_ALLOW_HEADERS,
            header::HeaderValue::from_static(
                "Content-Type, Authorization, X-Api-Key, Mcp-Session-Id, Mcp-Protocol-Version",
            ),
        );
        response.headers_mut().insert(
            header::ACCESS_CONTROL_MAX_AGE,
            header::HeaderValue::from_static("86400"),
        );
        return Ok(response);
    }
    if path != "/mcp" {
        return Ok(response(
            StatusCode::NOT_FOUND,
            json!({"error": "not found"}),
        ));
    }
    if request.method() == Method::GET
        || request.method() == Method::DELETE
        || request.method() == Method::PUT
    {
        let mut response = rpc_error(
            StatusCode::METHOD_NOT_ALLOWED,
            -32000,
            "本服务仅支持 POST /mcp（Streamable HTTP，无 SSE 推送）",
        );
        response.headers_mut().insert(
            header::ALLOW,
            header::HeaderValue::from_static("POST, OPTIONS"),
        );
        return Ok(response);
    }
    if request.method() != Method::POST {
        return Ok(rpc_error(
            StatusCode::METHOD_NOT_ALLOWED,
            -32000,
            "method not allowed",
        ));
    }
    if let Some(content_type) = request.headers().get(header::CONTENT_TYPE) {
        let media_type = content_type
            .to_str()
            .unwrap_or_default()
            .split(';')
            .next()
            .unwrap_or_default()
            .trim();
        if !media_type.eq_ignore_ascii_case("application/json") {
            return Ok(rpc_error(
                StatusCode::UNSUPPORTED_MEDIA_TYPE,
                -32700,
                "Content-Type must be application/json",
            ));
        }
    }
    if !check_auth(&state, remote, request.headers()) {
        // The body has not been consumed. Closing the connection is essential;
        // otherwise leftover bytes could be parsed as a second HTTP request.
        let mut response = rpc_error(
            StatusCode::UNAUTHORIZED,
            -32000,
            "未授权：请携带 qBittorrent 的 Web API Key（Authorization: Bearer <key> 或 X-Api-Key）。",
        );
        response.headers_mut().insert(
            header::CONNECTION,
            header::HeaderValue::from_static("close"),
        );
        response.headers_mut().insert(
            header::WWW_AUTHENTICATE,
            header::HeaderValue::from_static("Bearer"),
        );
        return Ok(response);
    }

    let headers = request.headers().clone();
    if let Some(length) = headers.get(header::CONTENT_LENGTH) {
        match length.to_str().ok().and_then(|v| v.parse::<usize>().ok()) {
            Some(length) if length > MAX_BODY_BYTES => {
                let mut response = rpc_error(
                    StatusCode::PAYLOAD_TOO_LARGE,
                    -32700,
                    "请求体过大（上限 1 MiB）",
                );
                response.headers_mut().insert(
                    header::CONNECTION,
                    header::HeaderValue::from_static("close"),
                );
                return Ok(response);
            }
            Some(_) => {}
            None => {
                let mut response = rpc_error(
                    StatusCode::BAD_REQUEST,
                    -32700,
                    "Parse error: Content-Length 非法",
                );
                response.headers_mut().insert(
                    header::CONNECTION,
                    header::HeaderValue::from_static("close"),
                );
                return Ok(response);
            }
        }
    }

    let limited = Limited::new(request.into_body(), MAX_BODY_BYTES);
    let collected = match limited.collect().await {
        Ok(body) => body.to_bytes(),
        Err(error) => {
            let too_large = error.downcast_ref::<LengthLimitError>().is_some();
            let mut response = if too_large {
                rpc_error(
                    StatusCode::PAYLOAD_TOO_LARGE,
                    -32700,
                    "请求体过大（上限 1 MiB）",
                )
            } else {
                rpc_error(StatusCode::BAD_REQUEST, -32700, "Parse error: 请求体不完整")
            };
            response.headers_mut().insert(
                header::CONNECTION,
                header::HeaderValue::from_static("close"),
            );
            return Ok(response);
        }
    };
    let message = match serde_json::from_slice::<Value>(&collected) {
        Ok(message) => message,
        Err(_) => {
            return Ok(rpc_error(
                StatusCode::BAD_REQUEST,
                -32700,
                "Parse error: 请求体不是合法 JSON",
            ));
        }
    };

    if let Value::Array(messages) = &message {
        if messages.is_empty() {
            return Ok(rpc_error(
                StatusCode::BAD_REQUEST,
                -32600,
                "Invalid Request: 空批次",
            ));
        }
        let mut responses = Vec::with_capacity(messages.len());
        for message in messages {
            match dispatch_with_state(message, &state).await {
                Ok(MessageAction::Reply(value)) => responses.push(value),
                Ok(MessageAction::Notification) => {}
                Err(error) => responses.push(error.into_value(Value::Null)),
            }
        }
        return Ok(if responses.is_empty() {
            empty_response(StatusCode::ACCEPTED)
        } else {
            response(StatusCode::OK, Value::Array(responses))
        });
    }

    match dispatch_with_state(&message, &state).await {
        Ok(MessageAction::Reply(value)) => Ok(response(StatusCode::OK, value)),
        Ok(MessageAction::Notification) => Ok(empty_response(StatusCode::ACCEPTED)),
        Err(error) => {
            let status = if error.code == -32600 {
                StatusCode::BAD_REQUEST
            } else {
                StatusCode::OK
            };
            Ok(response(
                status,
                error.into_value(invalid_request_id(&message)),
            ))
        }
    }
}

fn invalid_request_id(message: &Value) -> Value {
    message
        .get("id")
        .filter(|id| valid_id(id))
        .cloned()
        .unwrap_or(Value::Null)
}

fn valid_id(id: &Value) -> bool {
    id.is_null() || id.is_string() || id.is_i64() || id.is_u64()
}

#[derive(Debug, PartialEq)]
enum MessageAction {
    Reply(Value),
    Notification,
}

#[derive(Debug)]
struct RpcError {
    code: i64,
    message: String,
}

impl RpcError {
    fn new(code: i64, message: impl Into<String>) -> Self {
        Self {
            code,
            message: message.into(),
        }
    }

    fn into_value(self, id: Value) -> Value {
        json!({
            "jsonrpc": "2.0",
            "id": id,
            "error": {"code": self.code, "message": self.message},
        })
    }
}

async fn dispatch_with_state(
    message: &Value,
    state: &ServerState,
) -> std::result::Result<MessageAction, RpcError> {
    let allow_dangerous = state.config.allow_dangerous;
    let object = match message.as_object() {
        Some(object) => object,
        None => return Err(RpcError::new(-32600, "Invalid Request")),
    };
    let id = match object.get("id") {
        Some(id) if valid_id(id) => id.clone(),
        Some(_) => {
            return Err(RpcError::new(
                -32600,
                "Invalid Request: id must be a string, number or null",
            ));
        }
        None => Value::Null,
    };
    let is_notification = !object.contains_key("id");
    let method = match object.get("method").and_then(Value::as_str) {
        Some(method) => method,
        None => return Err(RpcError::new(-32600, "Invalid Request: missing method")),
    };
    if object.get("jsonrpc").and_then(Value::as_str) != Some("2.0") {
        return Err(RpcError::new(
            -32600,
            "Invalid Request: jsonrpc must be \"2.0\"",
        ));
    }
    if let Some(params) = object.get("params")
        && !params.is_object()
        && !params.is_array()
    {
        return Err(RpcError::new(
            -32602,
            "Invalid params: expected object or array",
        ));
    }
    // Match the reference: all notifications/* messages are fire-and-forget,
    // even if a client accidentally attached an id.
    if is_notification || method.starts_with("notifications/") {
        return Ok(MessageAction::Notification);
    }

    let result = match method {
        "initialize" => {
            let params = object.get("params").and_then(Value::as_object);
            let requested = params
                .and_then(|p| p.get("protocolVersion"))
                .and_then(Value::as_str)
                .unwrap_or_default();
            let protocol = if SUPPORTED_PROTOCOL_VERSIONS.contains(&requested) {
                requested
            } else {
                "2025-03-26"
            };
            json!({
                "protocolVersion": protocol,
                "capabilities": {"tools": {}},
                "serverInfo": {"name": "qbittorrent-mcp", "version": "1.0.0"},
            })
        }
        "ping" => json!({}),
        "tools/list" => json!({"tools": build_tools_schema(allow_dangerous)}),
        "tools/call" => {
            let params = object
                .get("params")
                .and_then(Value::as_object)
                .ok_or_else(|| RpcError::new(-32602, "Invalid params: expected object"))?;
            let name = params
                .get("name")
                .and_then(Value::as_str)
                .unwrap_or_default();
            if !tool_exists(name) {
                return Err(RpcError::new(-32602, format!("未知工具: {name}")));
            }
            let arguments = match params.get("arguments") {
                None | Some(Value::Null) => Map::new(),
                Some(Value::Object(arguments)) => arguments.clone(),
                _ => {
                    return Err(RpcError::new(
                        -32602,
                        "Invalid params: arguments must be an object",
                    ));
                }
            };
            if let Some(message) = dangerous_tool_message(name, &arguments, allow_dangerous) {
                json!({
                    "content": [{"type": "text", "text": message}],
                    "isError": true,
                })
            } else {
                match execute_tool(name, &arguments, state).await {
                    Ok(text) => {
                        json!({"content": [{"type": "text", "text": text}], "isError": false})
                    }
                    Err(text) => {
                        json!({"content": [{"type": "text", "text": text}], "isError": true})
                    }
                }
            }
        }
        _ => return Err(RpcError::new(-32601, format!("Method not found: {method}"))),
    };
    Ok(MessageAction::Reply(
        json!({"jsonrpc": "2.0", "id": id, "result": result}),
    ))
}

const SAFE_POST_ENDPOINTS: &[&str] = &[
    "torrents/add",
    "torrents/setCategory",
    "torrents/setTags",
    "torrents/addTags",
    "torrents/removeTags",
    "torrents/rename",
    "torrents/setShareLimits",
    "torrents/setDownloadLimit",
    "torrents/setUploadLimit",
    "torrents/setSuperSeeding",
    "torrents/reannounce",
    "torrents/recheck",
    "torrents/topPrio",
    "torrents/bottomPrio",
    "torrents/increasePrio",
    "torrents/decreasePrio",
    "torrents/filePrio",
    "transfer/setSpeedLimitsMode",
    "transfer/setDownloadLimit",
    "transfer/setUploadLimit",
    "transfer/toggleSpeedLimitsMode",
    "rss/addFolder",
    "rss/renameItem",
    "rss/removeItem",
    "rss/moveItem",
    "rss/markAsRead",
];

const SENSITIVE_PREFIXES: &[&str] = &[
    "auth/",
    "app/rotateapikey",
    "app/setpreferences",
    "app/logout",
    "app/exit",
    "app/shutdown",
];

fn canonical_path(path: &str) -> Option<String> {
    let path = path.trim();
    if path.is_empty() || path.contains(['?', '#', '\\', '\0']) {
        return None;
    }
    // Decode percent escapes for validation as well. Otherwise an encoded dot
    // segment or `auth%2f...` could be interpreted differently downstream.
    let decoded = percent_decode(path)?;
    if decoded.contains(['?', '#', '\\', '\0']) || decoded.starts_with("//") {
        return None;
    }
    if decoded
        .split('/')
        .any(|segment| segment == "." || segment == "..")
    {
        return None;
    }
    if decoded.to_ascii_lowercase().starts_with(API_PREFIX) {
        Some(decoded)
    } else if !decoded.starts_with('/') && !decoded.to_ascii_lowercase().starts_with("api/") {
        Some(format!("{API_PREFIX}{decoded}"))
    } else if decoded.starts_with('/') && !decoded.to_ascii_lowercase().starts_with("/api/") {
        Some(format!("{API_PREFIX}{}", &decoded[1..]))
    } else {
        None
    }
}

fn percent_decode(input: &str) -> Option<String> {
    let bytes = input.as_bytes();
    let mut output = Vec::with_capacity(bytes.len());
    let mut index = 0;
    while index < bytes.len() {
        if bytes[index] == b'%' {
            if index + 2 >= bytes.len() {
                return None;
            }
            let high = (bytes[index + 1] as char).to_digit(16)?;
            let low = (bytes[index + 2] as char).to_digit(16)?;
            output.push((high * 16 + low) as u8);
            index += 3;
        } else {
            output.push(bytes[index]);
            index += 1;
        }
    }
    String::from_utf8(output).ok()
}

fn endpoint(path: &str) -> &str {
    &path[API_PREFIX.len()..]
}

fn is_sensitive_endpoint(endpoint: &str) -> bool {
    let endpoint = endpoint.to_ascii_lowercase();
    SENSITIVE_PREFIXES
        .iter()
        .any(|prefix| endpoint.starts_with(prefix))
}

fn is_safe_post_endpoint(endpoint: &str) -> bool {
    SAFE_POST_ENDPOINTS.contains(&endpoint)
}

fn all_hashes(value: &Value) -> bool {
    match value {
        Value::String(value) => value.trim().eq_ignore_ascii_case("all"),
        Value::Array(values) => values.iter().any(|v| {
            v.as_str()
                .is_some_and(|s| s.trim().eq_ignore_ascii_case("all"))
        }),
        _ => false,
    }
}

fn api_write_blocked(
    method: &str,
    path: &str,
    params: &Map<String, Value>,
    allow_dangerous: bool,
) -> Option<String> {
    if !method.eq_ignore_ascii_case("POST") {
        return None;
    }
    let ep = endpoint(path);
    if is_sensitive_endpoint(ep) {
        return Some(format!(
            "端点被禁止透传: {path}（涉及鉴权或全局安全配置，防止 AI 锁死访问能力）"
        ));
    }
    if !allow_dangerous {
        if all_hashes(params.get("hashes").unwrap_or(&Value::Null)) {
            return Some(
                "对全部任务（hashes=all）的写操作属于高危，当前已被管理员禁用。".to_owned(),
            );
        }
        // Dedicated qb_add_torrent gates savepath too; the generic endpoint must
        // not provide a way around that gate.
        if ep.eq_ignore_ascii_case("torrents/add")
            && params
                .get("savepath")
                .and_then(Value::as_str)
                .is_some_and(|s| !s.trim().is_empty())
        {
            return Some("指定 savepath 属于高危操作，当前已被管理员禁用。".to_owned());
        }
        if !is_safe_post_endpoint(ep) {
            return Some(format!(
                "POST 请求属于写操作 ({path})，当前已被管理员禁用。请在 MCP 服务设置中开启「允许高危操作」后重试。"
            ));
        }
    }
    None
}

fn dangerous_tool_message(
    name: &str,
    arguments: &Map<String, Value>,
    allow_dangerous: bool,
) -> Option<String> {
    let dangerous = matches!(
        name,
        "qb_start_torrents" | "qb_stop_torrents" | "qb_delete_torrents"
    );
    let custom_savepath = name == "qb_add_torrent"
        && arguments
            .get("savepath")
            .and_then(Value::as_str)
            .is_some_and(|s| !s.trim().is_empty());
    if allow_dangerous || (!dangerous && !custom_savepath) {
        return None;
    }
    if custom_savepath {
        Some("指定 savepath 属于高危操作，当前已被管理员禁用。请开启「允许高危操作」后重试，或省略 savepath 使用默认下载目录。".to_owned())
    } else {
        Some(format!(
            "该操作属于高危操作（{name}），当前已被管理员禁用。请在 qBittorrent 应用标题栏「MCP 服务设置」中开启「允许高危操作」后重试。"
        ))
    }
}

fn tool_exists(name: &str) -> bool {
    matches!(
        name,
        "qb_app_info"
            | "qb_global_status"
            | "qb_list_torrents"
            | "qb_torrent_detail"
            | "qb_add_torrent"
            | "qb_start_torrents"
            | "qb_stop_torrents"
            | "qb_delete_torrents"
            | "qb_api_request"
    )
}

fn build_tools_schema(allow_dangerous: bool) -> Vec<Value> {
    let definitions: Vec<(&str, &str, Value, bool)> = vec![
        (
            "qb_app_info",
            "获取 qBittorrent 版本信息与 MCP 服务信息",
            json!({"type":"object","properties":{}}),
            false,
        ),
        (
            "qb_global_status",
            "获取全局传输状态（当前下载/上传速度、总量、连接状态等）",
            json!({"type":"object","properties":{}}),
            false,
        ),
        (
            "qb_list_torrents",
            "列出下载任务。filter 可选 all/downloading/seeding/completed/stopped 等",
            json!({
                "type":"object","properties":{
                    "filter":{"type":"string"},"category":{"type":"string"},"tag":{"type":"string"},
                    "sort":{"type":"string"},"limit":{"type":"integer","description":"返回条数上限，默认 50"}
                }
            }),
            false,
        ),
        (
            "qb_torrent_detail",
            "获取单个任务的详情（属性 + 文件列表）",
            json!({
                "type":"object","properties":{"hash":{"type":"string"}},"required":["hash"]
            }),
            false,
        ),
        (
            "qb_add_torrent",
            "添加下载任务（磁力链接或 .torrent 的 HTTP(S) 地址）",
            json!({
                "type":"object","properties":{
                    "urls":{"type":"array","items":{"type":"string"}},"savepath":{"type":"string","description":"可选：保存目录（绝对路径）"},
                    "category":{"type":"string"},"stopped":{"type":"boolean"}
                },"required":["urls"]
            }),
            false,
        ),
        (
            "qb_start_torrents",
            "开始（恢复）下载任务",
            json!({
                "type":"object","properties":{"hashes":{"type":"array","items":{"type":"string"},"description":"任务 hash 数组或 \"all\""}},"required":["hashes"]
            }),
            true,
        ),
        (
            "qb_stop_torrents",
            "停止（暂停）下载任务",
            json!({
                "type":"object","properties":{"hashes":{"type":"array","items":{"type":"string"},"description":"任务 hash 数组或 \"all\""}},"required":["hashes"]
            }),
            true,
        ),
        (
            "qb_delete_torrents",
            "删除下载任务",
            json!({
                "type":"object","properties":{"hashes":{"type":"array","items":{"type":"string"}},"delete_files":{"type":"boolean","default":false}},"required":["hashes"]
            }),
            true,
        ),
        (
            "qb_api_request",
            "通用 API 透传：调用 qBittorrent WebUI API。GET 查询始终允许；常用低风险 POST 允许，其余写操作需开启「允许高危操作」；鉴权与全局配置类端点永久禁止。",
            json!({
                "type":"object","properties":{
                    "method":{"type":"string","enum":["GET","POST"],"default":"GET"},
                    "path":{"type":"string","description":"如 /api/v2/torrents/info，也可省略 /api/v2 前缀"},
                    "params":{"type":"object"}
                },"required":["path"]
            }),
            false,
        ),
    ];
    definitions
        .into_iter()
        .map(|(name, description, input_schema, dangerous)| {
            let mut description = description.to_owned();
            if dangerous && !allow_dangerous {
                description.push_str("（注意：该工具已被管理员禁用，调用会返回错误）");
            }
            json!({
                "name": name, "description": description, "inputSchema": input_schema,
                "annotations": {"readOnlyHint": !dangerous}
            })
        })
        .collect()
}

async fn execute_tool(
    name: &str,
    args: &Map<String, Value>,
    state: &ServerState,
) -> std::result::Result<String, String> {
    let context = ToolContext::new(state);
    match name {
        "qb_app_info" => context.app_info().await,
        "qb_global_status" => context.global_status().await,
        "qb_list_torrents" => context.list_torrents(args).await,
        "qb_torrent_detail" => context.torrent_detail(args).await,
        "qb_add_torrent" => {
            context
                .add_torrent(args, state.config.allow_dangerous)
                .await
        }
        "qb_start_torrents" => context.torrents_action(&["start", "resume"], args).await,
        "qb_stop_torrents" => context.torrents_action(&["stop", "pause"], args).await,
        "qb_delete_torrents" => context.delete_torrents(args).await,
        "qb_api_request" => {
            context
                .api_request(args, state.config.allow_dangerous)
                .await
        }
        _ => Err(format!("未知工具: {name}")),
    }
}

/// qBittorrent execution context, sharing the listener's connection pool.
struct ToolContext {
    webui_port: u16,
    client: reqwest::Client,
}

impl ToolContext {
    fn new(state: &ServerState) -> Self {
        Self {
            webui_port: state.config.webui_port,
            client: state.qbt.clone(),
        }
    }

    async fn request(
        &self,
        method: Method,
        path: &str,
        params: Vec<(String, String)>,
    ) -> std::result::Result<QbtResponse, String> {
        let mut url = reqwest::Url::parse(&format!("http://127.0.0.1:{}{}", self.webui_port, path))
            .map_err(|e| format!("invalid qBittorrent endpoint: {e}"))?;
        if !params.is_empty() {
            url.query_pairs_mut().extend_pairs(params.iter().cloned());
        }
        let request = if method == Method::POST {
            self.client.post(url).form(&params)
        } else {
            self.client.get(url)
        };
        let response = request
            .send()
            .await
            .map_err(|e| format!("无法连接 qBittorrent: {e}"))?;
        let status = response.status().as_u16();
        let bytes = response
            .bytes()
            .await
            .map_err(|e| format!("读取 qBittorrent 响应失败: {e}"))?;
        let data = serde_json::from_slice(&bytes)
            .unwrap_or_else(|_| Value::String(String::from_utf8_lossy(&bytes).into_owned()));
        Ok(QbtResponse { status, data })
    }

    async fn app_info(&self) -> std::result::Result<String, String> {
        let version = self
            .request(Method::GET, "/api/v2/app/version", vec![])
            .await?;
        if version.status != 200 {
            return Err(format!(
                "无法连接 qBittorrent（HTTP {}），请确认应用正在运行",
                version.status
            ));
        }
        let webui = self
            .request(Method::GET, "/api/v2/app/webuiVersion", vec![])
            .await
            .ok();
        Ok(pretty_json(&json!({
            "qbit_version": version.data,
            "webui_version": webui.filter(|r| r.status == 200).map(|r| r.data),
            "mcp_server": {"name": "qbittorrent-mcp", "version": "1.0.0"},
        })))
    }

    async fn global_status(&self) -> std::result::Result<String, String> {
        let result = self
            .request(Method::GET, "/api/v2/transfer/info", vec![])
            .await?;
        if result.status != 200 || !result.data.is_object() {
            return Err(format!("获取全局状态失败 (HTTP {})", result.status));
        }
        let data = result.data.as_object().unwrap();
        let filtered: Map<String, Value> = [
            "dl_info_speed",
            "dl_info_data",
            "up_info_speed",
            "up_info_data",
            "dl_rate_limit",
            "up_rate_limit",
            "connection_status",
            "dht_nodes",
        ]
        .iter()
        .map(|key| {
            (
                (*key).to_owned(),
                data.get(*key).cloned().unwrap_or(Value::Null),
            )
        })
        .collect();
        Ok(pretty_json(&Value::Object(filtered)))
    }

    async fn list_torrents(
        &self,
        args: &Map<String, Value>,
    ) -> std::result::Result<String, String> {
        let mut params = Vec::new();
        for key in ["filter", "category", "tag", "sort", "limit"] {
            if let Some(value) = args
                .get(key)
                .filter(|v| !v.is_null() && v.as_str() != Some(""))
            {
                params.push((key.to_owned(), form_value(value)));
            }
        }
        let result = self
            .request(Method::GET, "/api/v2/torrents/info", params)
            .await?;
        if result.status != 200 || !result.data.is_array() {
            return Err(format!("获取任务列表失败 (HTTP {})", result.status));
        }
        let torrents = result.data.as_array().unwrap();
        let limit = args.get("limit").and_then(Value::as_u64).unwrap_or(50) as usize;
        let trimmed: Vec<Value> = torrents.iter().take(limit).map(trim_torrent).collect();
        Ok(pretty_json(
            &json!({"total": torrents.len(), "returned": trimmed.len(), "torrents": trimmed}),
        ))
    }

    async fn torrent_detail(
        &self,
        args: &Map<String, Value>,
    ) -> std::result::Result<String, String> {
        let hash = args
            .get("hash")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .trim();
        if hash.is_empty() {
            return Err("缺少参数 hash".to_owned());
        }
        let hash = vec![("hash".to_owned(), hash.to_owned())];
        let files = self
            .request(Method::GET, "/api/v2/torrents/files", hash.clone())
            .await;
        let props = self
            .request(Method::GET, "/api/v2/torrents/properties", hash)
            .await;
        let files_ok = files.as_ref().is_ok_and(|r| r.status == 200);
        let props_ok = props.as_ref().is_ok_and(|r| r.status == 200);
        if !files_ok && !props_ok {
            return Err(format!(
                "获取任务详情失败 (HTTP {}/{})，请确认 hash 是否有效",
                http_status(&files),
                http_status(&props)
            ));
        }
        let mut output = Map::new();
        output.insert("hash".to_owned(), json!(hash_value(args)));
        if let Some(props) = props.ok().filter(|r| r.status == 200)
            && let Some(props) = props.data.as_object()
        {
            let selected: Map<String, Value> = [
                "save_path",
                "total_size",
                "piece_size",
                "dl_limit",
                "up_limit",
                "seeding_time",
                "time_elapsed",
                "share_ratio",
                "addition_date",
                "completion_date",
                "created_by",
                "comment",
            ]
            .iter()
            .map(|key| {
                (
                    (*key).to_owned(),
                    props.get(*key).cloned().unwrap_or(Value::Null),
                )
            })
            .collect();
            output.insert("properties".to_owned(), Value::Object(selected));
        }
        if let Some(files) = files.ok().filter(|r| r.status == 200)
            && let Some(files) = files.data.as_array()
        {
            let selected: Vec<Value> = files.iter().map(|file| json!({
                "name": file.get("name"), "size": file.get("size"),
                "progress": file.get("progress").and_then(Value::as_f64).unwrap_or(0.0) * 100.0,
            })).collect();
            output.insert("files".to_owned(), Value::Array(selected));
        }
        Ok(pretty_json(&Value::Object(output)))
    }

    async fn add_torrent(
        &self,
        args: &Map<String, Value>,
        allow_dangerous: bool,
    ) -> std::result::Result<String, String> {
        let urls: Vec<String> = match args.get("urls") {
            Some(Value::String(value)) => vec![value.clone()],
            Some(Value::Array(values)) => values
                .iter()
                .filter_map(Value::as_str)
                .map(str::to_owned)
                .collect(),
            _ => vec![],
        };
        let urls: Vec<String> = urls
            .iter()
            .map(|u| u.trim().to_owned())
            .filter(|u| !u.is_empty())
            .collect();
        if urls.is_empty() {
            return Err("缺少参数 urls（磁力链接或 .torrent 的 HTTP(S) 地址，可多个）".to_owned());
        }
        let mut params = vec![("urls".to_owned(), urls.join("\n"))];
        let savepath = args
            .get("savepath")
            .and_then(Value::as_str)
            .unwrap_or_default()
            .trim();
        if !savepath.is_empty() {
            if !allow_dangerous {
                return Err("指定 savepath 属于高危操作，当前已被管理员禁用。".to_owned());
            }
            if !savepath.starts_with('/') {
                return Err("savepath 必须是绝对路径".to_owned());
            }
            params.push(("savepath".to_owned(), savepath.to_owned()));
        }
        if let Some(category) = args.get("category").filter(|v| !v.is_null()) {
            params.push(("category".to_owned(), form_value(category)));
        }
        if args
            .get("stopped")
            .and_then(Value::as_bool)
            .unwrap_or(false)
        {
            params.push(("stopped".to_owned(), "true".to_owned()));
        }
        let status = self
            .request(Method::POST, "/api/v2/torrents/add", params)
            .await?;
        if status.status == 200 {
            Ok(format!(
                "已提交 {} 个下载任务（qBittorrent 返回 Ok.）",
                urls.len()
            ))
        } else {
            Err(format!(
                "添加失败 (HTTP {}) {}",
                status.status,
                response_text(&status.data)
            ))
        }
    }

    async fn torrents_action(
        &self,
        actions: &[&str],
        args: &Map<String, Value>,
    ) -> std::result::Result<String, String> {
        let hashes = normalize_hashes(args.get("hashes"), true)
            .ok_or_else(|| "缺少参数 hashes（任务 hash 数组或 \"all\"）".to_owned())?;
        if hashes.is_empty() {
            return Err("缺少参数 hashes（任务 hash 数组或 \"all\"）".to_owned());
        }
        let joined = hashes.join("|");
        let mut last = None;
        for action in actions {
            let result = self
                .request(
                    Method::POST,
                    &format!("/api/v2/torrents/{action}"),
                    vec![("hashes".to_owned(), joined.clone())],
                )
                .await;
            match result {
                Ok(response) if response.status == 200 => {
                    return Ok(format!("操作成功 ({action})"));
                }
                Ok(response) => last = Some((response.status, response_text(&response.data))),
                Err(error) => last = Some((0, error)),
            }
        }
        let (status, text) = last.unwrap_or((0, "no endpoint attempted".to_owned()));
        Err(format!("操作失败 (HTTP {status}) {text}"))
    }

    async fn delete_torrents(
        &self,
        args: &Map<String, Value>,
    ) -> std::result::Result<String, String> {
        let hashes = normalize_hashes(args.get("hashes"), false)
            .ok_or_else(|| "缺少参数 hashes（任务 hash 数组）".to_owned())?;
        if hashes.is_empty() {
            return Err("缺少参数 hashes（任务 hash 数组）".to_owned());
        }
        let delete_files = args
            .get("delete_files")
            .and_then(Value::as_bool)
            .unwrap_or(false);
        let response = self
            .request(
                Method::POST,
                "/api/v2/torrents/delete",
                vec![
                    ("hashes".to_owned(), hashes.join("|")),
                    ("deleteFiles".to_owned(), delete_files.to_string()),
                ],
            )
            .await?;
        if response.status == 200 {
            Ok(format!(
                "已删除 {} 个任务 (deleteFiles={})",
                hashes.len(),
                delete_files
            ))
        } else {
            Err(format!(
                "删除失败 (HTTP {}) {}",
                response.status,
                response_text(&response.data)
            ))
        }
    }

    async fn api_request(
        &self,
        args: &Map<String, Value>,
        allow_dangerous: bool,
    ) -> std::result::Result<String, String> {
        let method = args
            .get("method")
            .and_then(Value::as_str)
            .unwrap_or("GET")
            .to_ascii_uppercase();
        if method != "GET" && method != "POST" {
            return Err("仅支持 GET / POST".to_owned());
        }
        let path = canonical_path(args.get("path").and_then(Value::as_str).unwrap_or_default())
            .ok_or_else(|| {
                "参数 path 无效：需为 /api/v2/ 下的端点，如 /api/v2/torrents/info".to_owned()
            })?;
        let params = match args.get("params") {
            None | Some(Value::Null) => Map::new(),
            Some(Value::Object(params)) => params.clone(),
            _ => return Err("参数 params 需为键值对对象".to_owned()),
        };
        if is_sensitive_endpoint(endpoint(&path)) {
            return Err(format!(
                "端点被禁止透传: {path}（涉及鉴权或全局安全配置，防止 AI 锁死访问能力）"
            ));
        }
        if let Some(message) = api_write_blocked(&method, &path, &params, allow_dangerous) {
            return Err(message);
        }
        let form: Vec<(String, String)> = params
            .into_iter()
            .map(|(key, value)| (key, form_value(&value)))
            .collect();
        let response = self
            .request(
                if method == "GET" {
                    Method::GET
                } else {
                    Method::POST
                },
                &path,
                form,
            )
            .await?;
        match response.status {
            0 => Err("无法连接 qBittorrent，请确认应用正在运行".to_owned()),
            404 => Err(format!("端点不存在 (404): {path}，请核对 WebUI API 文档")),
            200 => Ok(pretty_json(&match response.data {
                Value::String(text) => json!({"message": text}),
                data => data,
            })),
            status => Err(format!(
                "调用失败 (HTTP {status}): {}",
                response_text(&response.data)
            )),
        }
    }
}

fn hash_value(args: &Map<String, Value>) -> String {
    args.get("hash")
        .and_then(Value::as_str)
        .unwrap_or_default()
        .trim()
        .to_owned()
}

fn http_status(result: &std::result::Result<QbtResponse, String>) -> String {
    result
        .as_ref()
        .map(|r| r.status.to_string())
        .unwrap_or_else(|_| "连接失败".to_owned())
}

fn normalize_hashes(value: Option<&Value>, allow_all: bool) -> Option<Vec<String>> {
    match value {
        Some(Value::String(value)) if value.trim().eq_ignore_ascii_case("all") && allow_all => {
            Some(vec!["all".to_owned()])
        }
        Some(Value::String(value)) => Some(vec![value.trim().to_owned()]),
        Some(Value::Array(values)) => Some(
            values
                .iter()
                .filter_map(|v| v.as_str().map(str::trim).filter(|s| !s.is_empty()))
                .map(str::to_owned)
                .collect(),
        ),
        _ => None,
    }
}

fn trim_torrent(torrent: &Value) -> Value {
    let object = torrent.as_object();
    let get = |key: &str| object.and_then(|o| o.get(key));
    let progress = get("progress").and_then(Value::as_f64).unwrap_or(0.0) * 100.0;
    json!({
        "hash": get("hash"), "name": get("name"), "state": get("state"),
        "progress": (progress * 10.0).round() / 10.0, "size": get("size"),
        "dlspeed": get("dlspeed"), "upspeed": get("upspeed"), "eta": get("eta"),
        "ratio": get("ratio"), "category": get("category").filter(|v| !v.is_null()).cloned().unwrap_or_else(|| json!("")),
        "tags": get("tags").filter(|v| !v.is_null()).cloned().unwrap_or_else(|| json!([])),
        "save_path": get("save_path"),
    })
}

fn form_value(value: &Value) -> String {
    match value {
        Value::Null => "None".to_owned(),
        Value::Bool(value) => value.to_string(),
        Value::String(value) => value.clone(),
        Value::Number(_) | Value::Array(_) | Value::Object(_) => value.to_string(),
    }
}

fn response_text(value: &Value) -> String {
    match value {
        Value::String(text) => text.clone(),
        other => other.to_string(),
    }
}

fn pretty_json(value: &Value) -> String {
    serde_json::to_string_pretty(value).unwrap_or_else(|_| value.to_string())
}

#[cfg(test)]
mod tests {
    use super::*;
    use hyper::header::{HeaderMap, HeaderValue};

    async fn dispatch(
        message: &Value,
        allow_dangerous: bool,
    ) -> std::result::Result<MessageAction, RpcError> {
        let state = ServerState::new(McpRuntimeConfig {
            port: 0,
            webui_port: 0,
            config_path: PathBuf::new(),
            allow_dangerous,
        });
        dispatch_with_state(message, &state).await
    }

    #[test]
    fn parses_current_legacy_and_empty_keys() {
        assert_eq!(
            parse_config_api_key("[WebUI]\nAPIKey=current-key\n"),
            "current-key"
        );
        assert_eq!(
            parse_config_api_key("[WebUI]\nWebAPIKey = current \n[Other]\nAPIKey=wrong\n"),
            "current"
        );
        assert_eq!(
            parse_config_api_key("WebUI\\APIKey=legacy-key\n"),
            "legacy-key"
        );
        assert_eq!(
            parse_config_api_key("WebUI\\WebAPIKey=legacy-web-key\n"),
            "legacy-web-key"
        );
        assert_eq!(
            parse_config_api_key("[Preferences]\nAPIKey=not-webui\n"),
            ""
        );
        assert_eq!(parse_config_api_key(""), "");
    }

    #[test]
    fn api_key_comparison_is_exact_and_rejects_empty() {
        assert!(key_matches("secret", "secret"));
        assert!(!key_matches("secret", "Secret"));
        assert!(!key_matches("secret", "secret-longer"));
        assert!(!key_matches("secret", ""));
        assert!(!key_matches("", ""));
    }

    #[test]
    fn accepts_both_auth_headers_and_only_loopback_without_key() {
        let mut headers = HeaderMap::new();
        headers.insert(
            header::AUTHORIZATION,
            HeaderValue::from_static("Bearer abc"),
        );
        assert_eq!(supplied_api_key(&headers), "abc");
        headers.insert("x-api-key", HeaderValue::from_static("xyz"));
        assert_eq!(supplied_api_key(&headers), "xyz");
        headers.remove("x-api-key");
        headers.insert(
            header::AUTHORIZATION,
            HeaderValue::from_static("bEaReR  abc "),
        );
        assert_eq!(supplied_api_key(&headers), "abc");
        headers.insert(header::AUTHORIZATION, HeaderValue::from_static("Basic abc"));
        assert_eq!(supplied_api_key(&headers), "");
        assert!(is_loopback("127.0.0.1:1000".parse().unwrap()));
        assert!(is_loopback("[::1]:1000".parse().unwrap()));
        assert!(!is_loopback("192.168.1.2:1000".parse().unwrap()));
    }

    #[test]
    fn normalizes_api_paths_and_rejects_escapes() {
        assert_eq!(
            canonical_path("torrents/info").as_deref(),
            Some("/api/v2/torrents/info")
        );
        assert_eq!(
            canonical_path("/api/v2/torrents/info").as_deref(),
            Some("/api/v2/torrents/info")
        );
        assert_eq!(canonical_path("/api/v2/torrents/info?x=1"), None);
        assert!(is_sensitive_endpoint(
            &canonical_path("/api/v2/auth/login").unwrap()[API_PREFIX.len()..]
        ));
        assert_eq!(canonical_path("/api/v2/../auth/login"), None);
        assert_eq!(canonical_path("/api/v2/%2e%2e/auth/login"), None);
        assert_eq!(canonical_path("/api/v2/torrents/%2e%2e"), None);
        assert_eq!(canonical_path("/api/v2\\auth/login"), None);
        assert_eq!(canonical_path("/api/v2/torrents/%"), None);
        assert_eq!(canonical_path("/api/foo"), None);
        assert_eq!(canonical_path("/api/v2"), None);
    }

    #[test]
    fn sensitive_endpoints_are_always_blocked() {
        for path in [
            "/api/v2/auth/login",
            "/api/v2/app/rotateAPIKey",
            "/api/v2/app/setPreferences",
            "/api/v2/app/logout",
            "/api/v2/app/exit",
            "/api/v2/APP/SHUTDOWN",
            "/api/v2/auth%2flogin",
        ] {
            let path = canonical_path(path).unwrap();
            assert!(is_sensitive_endpoint(endpoint(&path)), "{path}");
            let args = Map::new();
            assert!(api_write_blocked("POST", &path, &args, false).is_some());
            assert!(api_write_blocked("POST", &path, &args, true).is_some());
        }
    }

    #[test]
    fn dangerous_tools_default_off_and_savepath_is_gated() {
        for name in [
            "qb_delete_torrents",
            "qb_start_torrents",
            "qb_stop_torrents",
        ] {
            assert!(dangerous_tool_message(name, &Map::new(), false).is_some());
            assert!(dangerous_tool_message(name, &Map::new(), true).is_none());
        }
        let mut args = Map::new();
        args.insert("savepath".to_owned(), json!("/data"));
        assert!(dangerous_tool_message("qb_add_torrent", &args, false).is_some());
        assert!(dangerous_tool_message("qb_add_torrent", &args, true).is_none());
        assert!(dangerous_tool_message("qb_list_torrents", &Map::new(), false).is_none());
    }

    #[test]
    fn generic_writes_obey_gate_including_hashes_all() {
        let path = "/api/v2/torrents/setShareLimits";
        assert!(api_write_blocked("POST", path, &Map::new(), false).is_none());
        assert!(api_write_blocked("POST", "/api/v2/torrents/delete", &Map::new(), false).is_some());
        assert!(api_write_blocked("POST", "/api/v2/torrents/delete", &Map::new(), true).is_none());
        let mut params = Map::new();
        params.insert("hashes".to_owned(), json!("ALL"));
        assert!(api_write_blocked("POST", path, &params, false).is_some());
        assert!(api_write_blocked("POST", path, &params, true).is_none());
        assert!(api_write_blocked("GET", path, &params, false).is_none());
        params.insert("hashes".to_owned(), json!(["all"]));
        assert!(api_write_blocked("POST", path, &params, false).is_some());
        let mut add = Map::new();
        add.insert("savepath".to_owned(), json!("/data"));
        assert!(api_write_blocked("POST", "/api/v2/torrents/add", &add, false).is_some());
        assert!(api_write_blocked("POST", "/api/v2/rss/addFeed", &Map::new(), false).is_some());
    }

    #[tokio::test]
    async fn initialize_negotiates_supported_protocols() {
        for version in SUPPORTED_PROTOCOL_VERSIONS {
            let message = json!({"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":version}});
            match dispatch(&message, false).await.unwrap() {
                MessageAction::Reply(value) => {
                    assert_eq!(value["result"]["protocolVersion"], version)
                }
                _ => panic!("initialize must reply"),
            }
        }
        let message = json!({"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2030-01-01"}});
        match dispatch(&message, false).await.unwrap() {
            MessageAction::Reply(value) => {
                assert_eq!(value["result"]["protocolVersion"], "2025-03-26")
            }
            _ => panic!("initialize must reply"),
        }
    }

    #[tokio::test]
    async fn jsonrpc_errors_and_notifications_are_spec_shaped() {
        let notification = json!({"jsonrpc":"2.0","method":"notifications/initialized"});
        assert_eq!(
            dispatch(&notification, false).await.unwrap(),
            MessageAction::Notification
        );
        let ping_notification = json!({"jsonrpc":"2.0","method":"ping"});
        assert_eq!(
            dispatch(&ping_notification, false).await.unwrap(),
            MessageAction::Notification
        );
        let unknown = json!({"jsonrpc":"2.0","id":"abc","method":"nope"});
        let error = dispatch(&unknown, false).await.unwrap_err();
        assert_eq!(error.code, -32601);
        let error = dispatch(&json!(null), false).await.unwrap_err();
        assert_eq!(error.code, -32600);
        assert_eq!(error.into_value(Value::Null)["jsonrpc"], "2.0");
        let invalid = dispatch(&json!({"jsonrpc":"1.0","id":1,"method":"ping"}), false)
            .await
            .unwrap_err();
        assert_eq!(invalid.code, -32600);
        let bad_id = dispatch(&json!({"jsonrpc":"2.0","id":{},"method":"ping"}), false)
            .await
            .unwrap_err();
        assert_eq!(bad_id.code, -32600);
        let bad_params = dispatch(
            &json!({"jsonrpc":"2.0","id":1,"method":"ping","params":"bad"}),
            false,
        )
        .await
        .unwrap_err();
        assert_eq!(bad_params.code, -32602);
    }

    #[tokio::test]
    async fn tool_list_and_calls_are_jsonrpc_results() {
        let list = json!({"jsonrpc":"2.0","id":2,"method":"tools/list"});
        match dispatch(&list, false).await.unwrap() {
            MessageAction::Reply(value) => {
                let tools = value["result"]["tools"].as_array().unwrap();
                assert_eq!(tools.len(), 9);
                assert!(
                    tools
                        .iter()
                        .find(|t| t["name"] == "qb_delete_torrents")
                        .unwrap()["description"]
                        .as_str()
                        .unwrap()
                        .contains("已被管理员禁用")
                );
            }
            _ => panic!("tools/list must reply"),
        }
        let call = json!({"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"qb_delete_torrents","arguments":{"hashes":["abc"]}}});
        match dispatch(&call, false).await.unwrap() {
            MessageAction::Reply(value) => {
                assert_eq!(value["id"], 3);
                assert_eq!(value["result"]["isError"], true);
            }
            _ => panic!("tools/call must reply"),
        }
        let unknown =
            json!({"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"missing"}});
        let error = dispatch(&unknown, false).await.unwrap_err();
        assert_eq!(error.code, -32602);
        match dispatch(&json!({"jsonrpc":"2.0","id":5,"method":"ping"}), false)
            .await
            .unwrap()
        {
            MessageAction::Reply(value) => {
                assert_eq!(value, json!({"jsonrpc":"2.0","id":5,"result":{}}))
            }
            _ => panic!("ping must reply"),
        }
    }

    #[test]
    fn key_cache_follows_rotation_and_file_removal() {
        let path = std::env::temp_dir().join(format!("qb-mcp-key-{}.conf", std::process::id()));
        let state = ServerState::new(McpRuntimeConfig {
            port: 0,
            webui_port: 0,
            config_path: path.clone(),
            allow_dangerous: false,
        });
        assert_eq!(state.api_key(), "");
        std::fs::write(&path, "[WebUI]\nAPIKey=first\n").unwrap();
        assert_eq!(state.api_key(), "first");
        assert_eq!(state.api_key(), "first");
        std::thread::sleep(Duration::from_millis(20));
        std::fs::write(&path, "WebUI\\WebAPIKey=second\n").unwrap();
        assert_eq!(state.api_key(), "second");
        std::fs::remove_file(&path).unwrap();
        assert_eq!(state.api_key(), "");
    }

    #[tokio::test]
    async fn run_honors_immediate_shutdown_and_returns() {
        let config = McpRuntimeConfig {
            port: 0,
            webui_port: 0,
            config_path: PathBuf::new(),
            allow_dangerous: false,
        };
        tokio::time::timeout(
            Duration::from_secs(2),
            run(config, async {
                tokio::task::yield_now().await;
            }),
        )
        .await
        .unwrap()
        .unwrap();
    }

    #[tokio::test]
    async fn http_transport_handles_batches_notifications_auth_and_limits() {
        let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let address = listener.local_addr().unwrap();
        let config_path =
            std::env::temp_dir().join(format!("qb-mcp-http-{}.conf", std::process::id()));
        let _ = std::fs::remove_file(&config_path);
        let (stop, stopped) = tokio::sync::oneshot::channel();
        let server = tokio::spawn(serve(
            listener,
            McpRuntimeConfig {
                port: address.port(),
                webui_port: 0,
                config_path: config_path.clone(),
                allow_dangerous: false,
            },
            async {
                let _ = stopped.await;
            },
        ));
        let client = reqwest::Client::new();
        let endpoint = format!("http://{address}/mcp");
        // Wait for the spawned task to enter its accept loop.
        for _ in 0..100 {
            if client
                .post(&endpoint)
                .json(&json!({"jsonrpc":"2.0","id":1,"method":"ping"}))
                .send()
                .await
                .is_ok()
            {
                break;
            }
            tokio::time::sleep(Duration::from_millis(10)).await;
        }
        let initialized: Value = client.post(&endpoint).json(&json!({
            "jsonrpc":"2.0","id":2,"method":"initialize","params":{"protocolVersion":"2025-06-18"}
        })).send().await.unwrap().json().await.unwrap();
        assert_eq!(initialized["result"]["protocolVersion"], "2025-06-18");
        assert_eq!(
            client
                .post(&endpoint)
                .json(&json!({"jsonrpc":"2.0","method":"notifications/initialized"}))
                .send()
                .await
                .unwrap()
                .status(),
            StatusCode::ACCEPTED
        );
        let batch: Value = client
            .post(&endpoint)
            .json(&json!([
                {"jsonrpc":"2.0","method":"notifications/initialized"},
                {"jsonrpc":"2.0","id":3,"method":"ping"}
            ]))
            .send()
            .await
            .unwrap()
            .json()
            .await
            .unwrap();
        assert_eq!(batch.as_array().unwrap().len(), 1);
        assert_eq!(batch[0]["id"], 3);
        assert_eq!(
            client
                .post(&endpoint)
                .json(&json!([]))
                .send()
                .await
                .unwrap()
                .status(),
            StatusCode::BAD_REQUEST
        );
        assert_eq!(
            client
                .post(&endpoint)
                .header(header::CONTENT_TYPE, "application/json")
                .body("{")
                .send()
                .await
                .unwrap()
                .status(),
            StatusCode::BAD_REQUEST
        );
        assert_eq!(
            client.get(&endpoint).send().await.unwrap().status(),
            StatusCode::METHOD_NOT_ALLOWED
        );
        assert_eq!(
            client
                .post(&endpoint)
                .header(header::CONTENT_LENGTH, (MAX_BODY_BYTES + 1).to_string())
                .body("")
                .send()
                .await
                .unwrap()
                .status(),
            StatusCode::PAYLOAD_TOO_LARGE
        );

        std::fs::write(&config_path, "[WebUI]\nAPIKey=rotated\n").unwrap();
        assert_eq!(
            client
                .post(&endpoint)
                .json(&json!({"jsonrpc":"2.0","id":4,"method":"ping"}))
                .send()
                .await
                .unwrap()
                .status(),
            StatusCode::UNAUTHORIZED
        );
        let authorized: Value = client
            .post(&endpoint)
            .header("X-Api-Key", "rotated")
            .json(&json!({"jsonrpc":"2.0","id":5,"method":"ping"}))
            .send()
            .await
            .unwrap()
            .json()
            .await
            .unwrap();
        assert_eq!(authorized["id"], 5);
        stop.send(()).unwrap();
        tokio::time::timeout(Duration::from_secs(2), server)
            .await
            .unwrap()
            .unwrap()
            .unwrap();
        std::fs::remove_file(&config_path).ok();
    }

    #[test]
    fn trims_torrent_payloads_like_the_reference() {
        let torrent =
            json!({"hash":"h","progress":0.126,"category":null,"tags":null,"extra":"discard"});
        let trimmed = trim_torrent(&torrent);
        assert_eq!(trimmed["progress"], 12.6);
        assert_eq!(trimmed["category"], "");
        assert_eq!(trimmed["tags"], json!([]));
        assert!(trimmed.get("extra").is_none());
    }

    #[test]
    fn normalizes_hash_arguments() {
        assert_eq!(
            normalize_hashes(Some(&json!("all")), true),
            Some(vec!["all".to_owned()])
        );
        assert_eq!(
            normalize_hashes(Some(&json!([" a ", "", "b"])), false),
            Some(vec!["a".to_owned(), "b".to_owned()])
        );
        assert!(normalize_hashes(Some(&json!(1)), false).is_none());
        assert!(normalize_hashes(None, false).is_none());
    }
}
