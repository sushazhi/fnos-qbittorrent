use std::{error::Error, time::Duration};

use anyhow::{Context, Result};
use bytes::Bytes;
use http_body_util::{BodyExt, Full, Limited, combinators::BoxBody};
use hyper::{
    Request, Response,
    body::Incoming,
    header::{CONTENT_ENCODING, CONTENT_LENGTH, CONTENT_TYPE, HOST, ORIGIN, REFERER},
};
use hyper_util::{
    client::legacy::{Client, connect::HttpConnector},
    rt::TokioExecutor,
};
use regex::Regex;

use crate::{browser_assets, cache::CachedResponse, html, state::AppState};

pub type BoxError = Box<dyn Error + Send + Sync>;
pub type ProxyBody = BoxBody<Bytes, BoxError>;

const MAX_BODY_BYTES: u64 = 64 * 1024 * 1024;
const LONG_CACHE: &str = "public, max-age=31536000, immutable";

pub fn full_response(
    status: u16,
    headers: Vec<(String, String)>,
    body: Bytes,
) -> Response<ProxyBody> {
    let mut builder = Response::builder().status(status);
    for (key, value) in headers {
        builder = builder.header(key, value);
    }
    builder
        .body(
            Full::new(body)
                .map_err(|_| -> BoxError {
                    Box::new(std::io::Error::other("infallible body error"))
                })
                .boxed(),
        )
        .expect("valid response")
}

pub fn json_response(status: u16, value: serde_json::Value) -> Response<ProxyBody> {
    full_response(
        status,
        vec![(
            "Content-Type".into(),
            "application/json; charset=utf-8".into(),
        )],
        Bytes::from(serde_json::to_vec(&value).unwrap_or_default()),
    )
}

pub fn empty_response(status: u16, headers: Vec<(String, String)>) -> Response<ProxyBody> {
    full_response(status, headers, Bytes::new())
}

pub async fn proxy_request(
    req: Request<Incoming>,
    state: &AppState,
    path: &str,
    query: Option<&str>,
) -> Result<Response<ProxyBody>> {
    let port = state.refresh_port().await;
    let method = req.method().clone();
    let request_headers = req.headers().clone();
    let referer = request_headers
        .get(REFERER)
        .and_then(|value| value.to_str().ok())
        .map(str::to_string);
    let is_head = method == hyper::Method::HEAD;
    let long_cache = is_hashed_asset(path);
    let cacheable =
        method == hyper::Method::GET && !path.starts_with("/api/") && is_static_asset(path);
    let is_home = path == "/" || path == "/index.html";
    let cache_key = format!("{method}:{path}");
    let ui_signature = ui_signature(state).await;
    let html_key = format!("html:{path}|{ui_signature}");

    if cacheable {
        if let Some(cached) = state.cache.lock().await.get(&cache_key) {
            return Ok(cached_response(cached, is_head, long_cache));
        }
    }
    if is_home {
        if let Some(cached) = state.cache.lock().await.get(&html_key) {
            return Ok(cached_response(cached, is_head, false));
        }
    }

    let body = if method == hyper::Method::GET || method == hyper::Method::HEAD {
        Bytes::new()
    } else {
        let limited = Limited::new(req.into_body(), MAX_BODY_BYTES as usize);
        limited
            .collect()
            .await
            .map_err(|error| anyhow::anyhow!(error.to_string()))?
            .to_bytes()
    };

    let mut connector = HttpConnector::new();
    connector.set_nodelay(true);
    connector.set_keepalive(Some(Duration::from_secs(30)));
    let client: Client<HttpConnector, Full<Bytes>> =
        Client::builder(TokioExecutor::new()).build(connector);

    let mut target_path = path.to_string();
    if let Some(query) = query {
        target_path.push('?');
        target_path.push_str(query);
    }
    let uri = format!("http://127.0.0.1:{port}{target_path}")
        .parse::<hyper::Uri>()
        .context("invalid upstream URI")?;

    let backend_url = format!("http://127.0.0.1:{port}");
    let mut builder = Request::builder().method(method.clone()).uri(uri);
    for (key, value) in &request_headers {
        let lower = key.as_str().to_ascii_lowercase();
        if matches!(
            lower.as_str(),
            "host" | "connection" | "transfer-encoding" | "accept-encoding" | "origin" | "referer"
        ) {
            continue;
        }
        builder = builder.header(key, value);
    }
    builder = builder
        .header(HOST, format!("127.0.0.1:{port}"))
        .header(ORIGIN, &backend_url)
        .header("Accept-Encoding", "gzip, deflate");
    if let Some(referer) = referer {
        let rewritten = rewrite_referer(&referer, &backend_url);
        builder = builder.header(REFERER, rewritten);
    }

    let upstream_request = builder
        .body(Full::new(body))
        .context("failed to build upstream request")?;
    let response = client
        .request(upstream_request)
        .await
        .context("upstream request failed")?;
    let status = response.status().as_u16();
    let headers = response.headers().clone();
    let content_type = headers
        .get(CONTENT_TYPE)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_ascii_lowercase();
    let is_html = content_type.contains("text/html");
    let content_encoding = headers
        .get(CONTENT_ENCODING)
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_string();

    let mut out_headers: Vec<(String, String)> = Vec::new();
    for (key, value) in &headers {
        let lower = key.as_str().to_ascii_lowercase();
        if matches!(
            lower.as_str(),
            "server" | "connection" | "transfer-encoding" | "content-length"
        ) {
            continue;
        }
        if lower == "x-frame-options" {
            continue;
        }
        if is_html
            && matches!(
                lower.as_str(),
                "content-encoding" | "content-security-policy"
            )
        {
            continue;
        }
        if long_cache && lower == "cache-control" {
            continue;
        }
        if let Ok(value) = value.to_str() {
            out_headers.push((key.as_str().to_string(), value.to_string()));
        }
    }
    if long_cache {
        out_headers.push(("Cache-Control".into(), LONG_CACHE.into()));
    }
    if is_html {
        out_headers.push((
            "Content-Security-Policy".into(),
            html::content_security_policy().into(),
        ));
    }

    if is_html {
        let collected = response
            .into_body()
            .collect()
            .await
            .context("failed to read HTML body")?;
        let raw_language = state.raw_language.read().await.clone();
        let head = browser_assets::head_scripts(
            &raw_language,
            &state.config.current_version,
            &state.config.current_arch,
            &state.config.prefix,
        );
        let body_scripts = browser_assets::body_scripts(&state.api_token);
        let rewritten = html::rewrite_and_inject(
            collected.to_bytes().as_ref(),
            &content_encoding,
            &state.config.prefix,
            &head,
            &body_scripts,
        )?;
        if is_home && (200..300).contains(&status) {
            state.cache.lock().await.put(
                html_key,
                CachedResponse {
                    status,
                    headers: out_headers.clone(),
                    body: rewritten.clone(),
                },
            );
        }
        out_headers.push(("Content-Length".into(), rewritten.len().to_string()));
        if is_head {
            return Ok(full_response(status, out_headers, Bytes::new()));
        }
        return Ok(full_response(status, out_headers, rewritten));
    }

    if cacheable && (200..300).contains(&status) {
        let collected = response
            .into_body()
            .collect()
            .await
            .context("failed to cache static body")?;
        let body = collected.to_bytes();
        state.cache.lock().await.put(
            cache_key,
            CachedResponse {
                status,
                headers: out_headers.clone(),
                body: body.clone(),
            },
        );
        out_headers.push(("Content-Length".into(), body.len().to_string()));
        if is_head {
            return Ok(full_response(status, out_headers, Bytes::new()));
        }
        return Ok(full_response(status, out_headers, body));
    }

    if is_head {
        if let Some(length) = headers.get(CONTENT_LENGTH).and_then(|v| v.to_str().ok()) {
            out_headers.push(("Content-Length".into(), length.into()));
        } else {
            out_headers.push(("Content-Length".into(), "0".into()));
        }
        return Ok(full_response(status, out_headers, Bytes::new()));
    }

    let body = response
        .into_body()
        .map_err(|e| -> BoxError { Box::new(e) })
        .boxed();
    let mut out = Response::builder()
        .status(status)
        .body(body)
        .context("failed to build streaming response")?;
    for (key, value) in out_headers {
        out.headers_mut().insert(
            hyper::header::HeaderName::from_bytes(key.as_bytes()).expect("valid header"),
            hyper::header::HeaderValue::from_str(&value).expect("valid header value"),
        );
    }
    Ok(out)
}

fn cached_response(cached: CachedResponse, is_head: bool, long_cache: bool) -> Response<ProxyBody> {
    let mut headers = cached.headers;
    if long_cache {
        headers.retain(|(key, _)| !key.eq_ignore_ascii_case("cache-control"));
        headers.push(("Cache-Control".into(), LONG_CACHE.into()));
    }
    headers.push(("Content-Length".into(), cached.body.len().to_string()));
    if is_head {
        full_response(cached.status, headers, Bytes::new())
    } else {
        full_response(cached.status, headers, cached.body)
    }
}

fn rewrite_referer(referer: &str, backend_url: &str) -> String {
    let re = Regex::new(r"^https?://[^/]+").expect("valid regex");
    re.replace(referer, backend_url).into_owned()
}

fn is_static_asset(path: &str) -> bool {
    let path = path.split('?').next().unwrap_or(path);
    let extension = path.rsplit('.').next().unwrap_or("").to_ascii_lowercase();
    matches!(
        extension.as_str(),
        "js" | "css"
            | "png"
            | "jpg"
            | "jpeg"
            | "gif"
            | "svg"
            | "ico"
            | "woff"
            | "woff2"
            | "ttf"
            | "eot"
    )
}

fn is_hashed_asset(path: &str) -> bool {
    let Some(name) = path.strip_prefix("/assets/") else {
        return false;
    };
    let Some((stem, extension)) = name.rsplit_once('.') else {
        return false;
    };
    if !(2..=5).contains(&extension.len()) || !extension.chars().all(|c| c.is_ascii_alphanumeric())
    {
        return false;
    }
    let Some((_, hash)) = stem.rsplit_once('-') else {
        return false;
    };
    hash.len() >= 8
        && hash
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || c == '_' || c == '-')
        && hash
            .chars()
            .any(|c| c.is_ascii_digit() || c.is_ascii_uppercase())
}

async fn ui_signature(state: &AppState) -> String {
    let Some(path) = &state.config.config_path else {
        return "none".into();
    };
    let metadata = tokio::fs::metadata(path).await.ok();
    let modified = metadata
        .and_then(|m| m.modified().ok())
        .and_then(|t| t.duration_since(std::time::UNIX_EPOCH).ok())
        .map(|d| d.as_nanos())
        .unwrap_or_default();
    let qbt = state.qbt_config().await;
    let alt = qbt
        .as_ref()
        .and_then(|c| c.alternative_ui())
        .map(|value| value.to_string())
        .unwrap_or_default();
    let root = qbt
        .as_ref()
        .and_then(|c| c.root_folder())
        .map(str::to_string)
        .unwrap_or_default();
    format!("{modified}:{alt}:{root}")
}
