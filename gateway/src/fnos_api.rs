use std::time::Duration;

use serde_json::{Value, json};
use tokio::{
    io::{AsyncReadExt, AsyncWriteExt},
    net::UnixStream,
    time::timeout,
};

const TRIM_SOCKET: &str = "/var/run/trim_open_gateway_apiscope.socket";

pub struct FnOsApi {
    token: String,
}

impl FnOsApi {
    pub fn from_env() -> Option<Self> {
        let token = std::env::var("TRIM_API_TOKEN").ok()?;
        if token.is_empty() {
            None
        } else {
            Some(Self { token })
        }
    }

    pub async fn call(&self, req_name: &str, data: Value) -> Option<Value> {
        let body = json!({
            "req": req_name,
            "appName": "qbittorrent",
            "data": data,
        })
        .to_string();
        let request = format!(
            "POST /api/v1/trimapp HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer {}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{}",
            self.token,
            body.len(),
            body
        );

        let mut stream = UnixStream::connect(TRIM_SOCKET).await.ok()?;
        stream.write_all(request.as_bytes()).await.ok()?;
        stream.shutdown().await.ok()?;

        let mut response = Vec::new();
        timeout(Duration::from_secs(5), stream.read_to_end(&mut response))
            .await
            .ok()?
            .ok()?;
        let header_end = response.windows(4).position(|w| w == b"\r\n\r\n")?;
        let body = &response[(header_end + 4)..];
        let parsed: Value = serde_json::from_slice(body).ok()?;
        if parsed.get("code").and_then(Value::as_i64) == Some(0) {
            parsed.get("data").cloned()
        } else {
            None
        }
    }

    pub async fn platform_config(&self) -> Option<Value> {
        self.call("trim.system.getPlatformConfig", json!({})).await
    }

    pub async fn convert_path(&self, path: &str, language: &str) -> Option<Value> {
        self.call(
            "trim.file.convertPath",
            json!({"path": [path], "language": language}),
        )
        .await
    }

    pub async fn check_user_acl(&self, path: &str, uid: &str) -> Option<Value> {
        self.call(
            "trim.file.checkUserACL",
            json!({"path": [path], "uid": uid}),
        )
        .await
    }
}

pub async fn raw_system_language(api: &Option<FnOsApi>) -> String {
    if let Ok(language) = std::env::var("TRIM_SYS_LANGUAGE") {
        let language = language.trim().to_string();
        if !language.is_empty() {
            return language;
        }
    }
    if let Some(api) = api {
        if let Some(config) = api.platform_config().await {
            for key in ["language", "locale", "systemLanguage"] {
                if let Some(value) = config.get(key).and_then(Value::as_str) {
                    return value.to_string();
                }
            }
        }
    }
    String::new()
}

pub fn map_system_language(raw: &str) -> Option<&'static str> {
    let lower = raw.to_ascii_lowercase();
    if lower.starts_with("zh") {
        if lower.contains("tw") || lower.contains("hk") || lower.contains("hant") {
            Some("zh-Hant")
        } else {
            Some("zh-Hans")
        }
    } else if lower.starts_with("pt-br") {
        Some("pt-BR")
    } else if lower.starts_with("ro") {
        Some("ro-RO")
    } else {
        [
            "cs", "de", "en", "es", "fr", "hu", "it", "ja", "ko", "nl", "pl", "ru", "tr", "uk",
        ]
        .into_iter()
        .find(|locale| lower.starts_with(locale))
    }
}
