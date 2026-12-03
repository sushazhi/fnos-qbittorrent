use std::path::Path;

use futures_util::StreamExt;
use http_body_util::{BodyExt, Limited, StreamBody};
use hyper::{
    Request, Response, StatusCode,
    body::{Frame, Incoming},
    header::ORIGIN,
};
use regex::Regex;
use subtle::ConstantTimeEq;
use tokio_util::io::ReaderStream;

use crate::{
    config::{McpConfig, QbtConfig},
    http_proxy::{BoxError, ProxyBody, empty_response, json_response},
    qbt_client::QbtClient,
    state::AppState,
};

const OWNED_APIS: &[&str] = &[
    "/api/download-path",
    "/api/set-save-path",
    "/api/mcp/config",
    "/api/mcp/key/rotate",
    "/api/update/check",
    "/api/update/install",
    "/api/update/status",
    "/api/update/download",
];

pub fn is_owned(path: &str) -> bool {
    OWNED_APIS.contains(&path)
}

pub async fn handle_owned_api(
    req: Request<Incoming>,
    state: &AppState,
    path: &str,
    _query: Option<&str>,
) -> Response<ProxyBody> {
    if !guard_ok(&req, state, path != "/api/update/download") {
        return json_response(
            403,
            serde_json::json!({"success": false, "error": "请求未通过来源校验，请刷新页面后重试"}),
        );
    }

    match path {
        "/api/download-path" => download_path(state).await,
        "/api/set-save-path" => set_save_path(req, state).await,
        "/api/mcp/config" => mcp_config(req, state).await,
        "/api/mcp/key/rotate" => rotate_api_key(state).await,
        "/api/update/check" => update_check(state).await,
        "/api/update/install" => update_install(state).await,
        "/api/update/status" => update_status(state).await,
        "/api/update/download" => update_download(state).await,
        _ => empty_response(
            404,
            vec![("Content-Type".into(), "application/json".into())],
        ),
    }
}

fn guard_ok(req: &Request<Incoming>, state: &AppState, require_token: bool) -> bool {
    let site = req
        .headers()
        .get("Sec-Fetch-Site")
        .and_then(|value| value.to_str().ok())
        .unwrap_or("")
        .to_ascii_lowercase();
    if !site.is_empty() && site != "same-origin" && site != "none" {
        return false;
    }
    if let Some(origin) = req
        .headers()
        .get(ORIGIN)
        .and_then(|value| value.to_str().ok())
    {
        let host = req
            .headers()
            .get(hyper::header::HOST)
            .and_then(|value| value.to_str().ok())
            .unwrap_or("");
        let origin_host = origin
            .split_once("://")
            .map(|(_, rest)| rest)
            .unwrap_or(origin)
            .split(['/', '?'])
            .next()
            .unwrap_or("")
            .split(':')
            .next()
            .unwrap_or("");
        let host_name = host.split(':').next().unwrap_or("");
        if host_name.is_empty() || origin_host != host_name {
            return false;
        }
    }
    if !require_token {
        return true;
    }
    let got = req
        .headers()
        .get("X-Qbt-Token")
        .and_then(|value| value.to_str().ok())
        .unwrap_or("");
    !got.is_empty() && bool::from(got.as_bytes().ct_eq(state.api_token.as_bytes()))
}

async fn download_path(state: &AppState) -> Response<ProxyBody> {
    let Some(path) = &state.config.config_path else {
        return json_response(
            200,
            serde_json::json!({"success": true, "path": "", "displayPath": "", "hasACL": true}),
        );
    };
    let text = tokio::fs::read_to_string(path).await.unwrap_or_default();
    let save_path = parse_save_path(&text).unwrap_or_default();
    let mut display_path = save_path.clone();
    if !save_path.is_empty() {
        if let Some(api) = &state.fnos_api {
            let language = state.raw_language.read().await.clone();
            if let Some(converted) = api.convert_path(&save_path, &language).await {
                if let Some(paths) = converted
                    .get("result")
                    .and_then(serde_json::Value::as_array)
                {
                    if let Some(path) = paths.first() {
                        if let Some(value) =
                            path.get("semanticPath").and_then(serde_json::Value::as_str)
                        {
                            display_path = value.to_string();
                        }
                    }
                }
            }
        }
    }
    json_response(
        200,
        serde_json::json!({
            "success": true,
            "path": save_path,
            "displayPath": display_path,
            "hasACL": true,
        }),
    )
}

async fn set_save_path(req: Request<Incoming>, state: &AppState) -> Response<ProxyBody> {
    let body = match read_json_body(req).await {
        Ok(body) => body,
        Err(response) => return response,
    };
    let path = body
        .get("path")
        .or_else(|| body.get("savePath"))
        .and_then(serde_json::Value::as_str)
        .unwrap_or("")
        .to_string();
    if !is_safe_path(&path) {
        return json_response(
            400,
            serde_json::json!({"success": false, "error": "下载路径必须是绝对路径且不能包含控制字符"}),
        );
    }
    let Some(config_path) = &state.config.config_path else {
        return json_response(
            500,
            serde_json::json!({"success": false, "error": "配置路径不可用"}),
        );
    };
    if let Err(error) = QbtConfig::set_value(config_path, "Session\\DefaultSavePath", &path).await {
        return json_response(
            500,
            serde_json::json!({"success": false, "error": error.to_string()}),
        );
    }
    if let Err(error) = QbtConfig::set_value(config_path, "Downloads\\SavePath", &path).await {
        return json_response(
            500,
            serde_json::json!({"success": false, "error": error.to_string()}),
        );
    }
    let port = state.refresh_port().await;
    let client = QbtClient::new(port);
    let _ = client
        .post_form(
            "/api/v2/app/setPreferences",
            &[("save_path", path.as_str())],
        )
        .await;
    json_response(
        200,
        serde_json::json!({"success": true, "path": path, "displayPath": path}),
    )
}

async fn mcp_config(req: Request<Incoming>, state: &AppState) -> Response<ProxyBody> {
    if req.method() == hyper::Method::GET {
        let config = state.mcp_config().await;
        let port = state.refresh_port().await;
        let api_key = state
            .qbt_config()
            .await
            .and_then(|config| config.api_key().map(str::to_string))
            .unwrap_or_default();
        return json_response(
            200,
            serde_json::json!({
                "success": true,
                "enabled": config.enabled,
                "port": config.port.unwrap_or(port.saturating_add(1)),
                "allowDangerous": config.allow_dangerous,
                "apiKey": api_key,
                "webuiPort": port,
            }),
        );
    }
    if req.method() != hyper::Method::POST {
        return empty_response(
            405,
            vec![("Content-Type".into(), "application/json".into())],
        );
    }
    let body = match read_json_body(req).await {
        Ok(body) => body,
        Err(response) => return response,
    };
    let enabled = body
        .get("enabled")
        .and_then(serde_json::Value::as_bool)
        .unwrap_or(false);
    let port = body
        .get("port")
        .and_then(serde_json::Value::as_u64)
        .map(|value| value as u16)
        .unwrap_or(0);
    if !(1024..=65535).contains(&port) {
        return json_response(
            400,
            serde_json::json!({"success": false, "error": "端口需在 1024–65535"}),
        );
    }
    let allow_dangerous = body
        .get("allowDangerous")
        .and_then(serde_json::Value::as_bool)
        .unwrap_or(false);
    let config = McpConfig {
        enabled,
        port: Some(port),
        allow_dangerous,
    };
    match state.replace_mcp_config(config).await {
        Ok(()) => json_response(200, serde_json::json!({"success": true})),
        Err(error) => json_response(
            500,
            serde_json::json!({"success": false, "error": error.to_string()}),
        ),
    }
}

async fn rotate_api_key(state: &AppState) -> Response<ProxyBody> {
    let port = state.refresh_port().await;
    let client = QbtClient::new(port);
    match client.post_form("/api/v2/app/rotateAPIKey", &[]).await {
        Ok(response) if response.status().is_success() => {
            match response.json::<serde_json::Value>().await {
                Ok(value) => json_response(
                    200,
                    serde_json::json!({"success": true, "apiKey": value.get("apiKey").cloned().unwrap_or(serde_json::Value::Null)}),
                ),
                Err(_) => json_response(
                    500,
                    serde_json::json!({"success": false, "error": "响应解析失败"}),
                ),
            }
        }
        Ok(response) => json_response(
            response.status().as_u16(),
            serde_json::json!({"success": false, "error": format!("HTTP {}", response.status())}),
        ),
        Err(error) => json_response(
            500,
            serde_json::json!({"success": false, "error": error.to_string()}),
        ),
    }
}

async fn update_check(state: &AppState) -> Response<ProxyBody> {
    match state.update.check().await {
        Ok(info) => json_response(
            200,
            serde_json::to_value(info).unwrap_or(serde_json::Value::Null),
        ),
        Err(error) => json_response(
            500,
            serde_json::json!({"success": false, "error": error.to_string()}),
        ),
    }
}

async fn update_install(state: &AppState) -> Response<ProxyBody> {
    match state.update.start_download().await {
        Ok(()) => json_response(
            200,
            serde_json::json!({"success": true, "message": "开始下载更新"}),
        ),
        Err(error) => json_response(
            500,
            serde_json::json!({"success": false, "error": error.to_string()}),
        ),
    }
}

async fn update_status(state: &AppState) -> Response<ProxyBody> {
    json_response(
        200,
        serde_json::to_value(state.update.status()).unwrap_or(serde_json::Value::Null),
    )
}

async fn update_download(state: &AppState) -> Response<ProxyBody> {
    let Some(path) = state.update.download_path() else {
        return json_response(
            404,
            serde_json::json!({"success": false, "error": "更新包不存在，请先点击一键更新"}),
        );
    };
    let file = match tokio::fs::File::open(&path).await {
        Ok(file) => file,
        Err(_) => {
            return json_response(
                404,
                serde_json::json!({"success": false, "error": "更新包不存在"}),
            );
        }
    };
    let size = file.metadata().await.map(|m| m.len()).unwrap_or(0);
    let filename = path
        .file_name()
        .and_then(|v| v.to_str())
        .unwrap_or("qbittorrent-update.fpk");
    let stream = ReaderStream::new(file).map(|item| {
        item.map(Frame::data)
            .map_err(|error| -> BoxError { Box::new(error) })
    });
    let body = http_body_util::BodyExt::boxed(StreamBody::new(stream));
    let mut response = Response::builder()
        .status(StatusCode::OK)
        .header("Content-Type", "application/octet-stream")
        .header(
            "Content-Disposition",
            format!("attachment; filename=\"{filename}\""),
        )
        .header("Content-Length", size)
        .body(body)
        .expect("valid download response");
    response.headers_mut().insert(
        "X-Update-Manual-Install",
        hyper::header::HeaderValue::from_static("true"),
    );
    response
}

async fn read_json_body(
    req: Request<Incoming>,
) -> std::result::Result<serde_json::Value, Response<ProxyBody>> {
    let limited = Limited::new(req.into_body(), 1024 * 1024);
    let body = match limited.collect().await {
        Ok(body) => body,
        Err(_) => {
            return Err(json_response(
                413,
                serde_json::json!({"success": false, "error": "请求体过大"}),
            ));
        }
    };
    serde_json::from_slice(body.to_bytes().as_ref()).map_err(|_| {
        json_response(
            400,
            serde_json::json!({"success": false, "error": "请求体不是合法 JSON"}),
        )
    })
}

fn parse_save_path(text: &str) -> Option<String> {
    let re = Regex::new(r"(?m)^(?:Session\\DefaultSavePath|Downloads\\SavePath)=(.*)$")
        .expect("valid regex");
    re.captures(text)
        .and_then(|captures| captures.get(1))
        .map(|value| value.as_str().trim().to_string())
}

fn is_safe_path(path: &str) -> bool {
    Path::new(path).is_absolute()
        && !path.chars().any(|c| c.is_control() || c == '\0')
        && !path.split('/').any(|part| part == "..")
}
