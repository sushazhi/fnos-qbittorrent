use std::{
    path::{Path, PathBuf},
    sync::Arc,
    time::{Duration, SystemTime},
};

use anyhow::Result;
use base64::Engine;
use tokio::sync::{RwLock, watch};

use crate::{
    cache::SharedResponseCache,
    config::{McpConfig, QbtConfig, RuntimeConfig},
    fnos_api::FnOsApi,
    mcp::McpRuntimeConfig,
    update::UpdateManager,
};

pub struct AppState {
    pub config: RuntimeConfig,
    pub api_token: String,
    pub cache: SharedResponseCache,
    pub update: UpdateManager,
    pub fnos_api: Option<FnOsApi>,
    pub raw_language: RwLock<String>,
    pub current_port: RwLock<u16>,
    pub port_checked_at: RwLock<SystemTime>,
    pub mcp_control: watch::Sender<Option<McpRuntimeConfig>>,
    pub mcp_control_rx: watch::Receiver<Option<McpRuntimeConfig>>,
    pub shutdown: watch::Sender<bool>,
}

impl AppState {
    pub async fn new(config: RuntimeConfig, update: UpdateManager) -> Result<Arc<Self>> {
        let fnos_api = FnOsApi::from_env();
        let raw_language = crate::fnos_api::raw_system_language(&fnos_api).await;
        let (mcp_control, mcp_control_rx) = watch::channel(None);
        let (shutdown, _) = watch::channel(false);
        Ok(Arc::new(Self {
            config,
            api_token: new_token(),
            cache: SharedResponseCache::default(),
            update,
            fnos_api,
            raw_language: RwLock::new(raw_language),
            current_port: RwLock::new(0),
            port_checked_at: RwLock::new(SystemTime::UNIX_EPOCH),
            mcp_control,
            mcp_control_rx,
            shutdown,
        }))
    }

    pub async fn refresh_port(&self) -> u16 {
        let now = SystemTime::now();
        {
            let checked = self.port_checked_at.read().await;
            if now.duration_since(*checked).unwrap_or(Duration::ZERO) < Duration::from_secs(5) {
                return *self.current_port.read().await;
            }
        }

        let mut port = self.current_port.write().await;
        let mut checked = self.port_checked_at.write().await;
        if let Some(path) = &self.config.config_path {
            if let Ok(text) = tokio::fs::read_to_string(path).await {
                if let Some(parsed) = QbtConfig::parse(&text).port() {
                    if *port == 0 || parsed != *port {
                        *port = parsed;
                        self.cache.lock().await.clear();
                    }
                }
            }
        }
        if *port == 0 {
            *port = self.config.initial_port;
        }
        *checked = now;
        *port
    }

    pub async fn qbt_config(&self) -> Option<QbtConfig> {
        let path = self.config.config_path.as_ref()?;
        let text = tokio::fs::read_to_string(path).await.ok()?;
        QbtConfig::parse(&text).into()
    }

    pub async fn mcp_config(&self) -> McpConfig {
        let Some(path) = &self.config.config_path else {
            return McpConfig::default();
        };
        let mcp_path = path.parent().unwrap_or(Path::new(".")).join("mcp.conf");
        McpConfig::read(mcp_path).await.unwrap_or_default()
    }

    pub async fn replace_mcp_config(&self, config: McpConfig) -> Result<()> {
        let path = self
            .config
            .config_path
            .as_ref()
            .ok_or_else(|| anyhow::anyhow!("qBittorrent config path is unavailable"))?;
        let mcp_path = path.parent().unwrap_or(Path::new(".")).join("mcp.conf");
        config.write(mcp_path).await?;
        self.reload_mcp(config).await;
        Ok(())
    }

    pub async fn reload_mcp(&self, config: McpConfig) {
        let port = self.refresh_port().await;
        let next = if config.enabled {
            Some(McpRuntimeConfig {
                port: config.port.unwrap_or(port.saturating_add(1)),
                webui_port: port,
                config_path: self
                    .config
                    .config_path
                    .clone()
                    .unwrap_or_else(|| PathBuf::from("qBittorrent.conf")),
                allow_dangerous: config.allow_dangerous,
            })
        } else {
            None
        };
        tracing::info!(
            enabled = next.is_some(),
            port = next.as_ref().map(|config| config.port),
            "MCP control updated"
        );
        let _ = self.mcp_control.send(next);
    }

    pub fn request_shutdown(&self) {
        let _ = self.shutdown.send(true);
    }
}

fn new_token() -> String {
    use rand::RngCore;
    let mut rng = rand::thread_rng();
    let mut bytes = [0u8; 24];
    rng.fill_bytes(&mut bytes);
    base64::engine::general_purpose::URL_SAFE_NO_PAD.encode(bytes)
}
