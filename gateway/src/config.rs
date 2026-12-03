//! Runtime gateway configuration, MCP settings, manifest version, and UI cache signature.

pub use crate::qbt_config::QbtConfig;
use anyhow::{Context, Result, bail};
use std::fs;
use std::path::{Path, PathBuf};

pub const DEFAULT_PREFIX: &str = "/app/qbittorrent";
pub const DEFAULT_UPDATE_REPO: &str = "sushazhi/fnos-qbittorrent";
pub const DEFAULT_VERSION: &str = "0.0.0";

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct RuntimeConfig {
    pub socket_path: String,
    pub target_host: String,
    pub initial_port: u16,
    pub config_path: Option<PathBuf>,
    pub prefix: String,
    pub update_repo: String,
    pub current_version: String,
    pub current_arch: String,
}

impl RuntimeConfig {
    pub fn from_args(
        socket: impl Into<String>,
        host: impl Into<String>,
        port: u16,
        config_path: Option<PathBuf>,
    ) -> Result<Self> {
        let socket = socket.into();
        let host = host.into();
        if socket.trim().is_empty() {
            bail!("gateway socket path must not be empty");
        }
        if host.trim().is_empty() {
            bail!("target host must not be empty");
        }
        if port == 0 {
            bail!("initial port must be in 1..=65535");
        }

        let current_version = resolve_current_version(config_path.as_deref());
        Ok(Self {
            socket_path: socket,
            target_host: host,
            initial_port: port,
            config_path,
            prefix: DEFAULT_PREFIX.to_string(),
            update_repo: DEFAULT_UPDATE_REPO.to_string(),
            current_version,
            current_arch: current_arch(),
        })
    }
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct McpConfig {
    pub enabled: bool,
    pub port: Option<u16>,
    pub allow_dangerous: bool,
}

impl McpConfig {
    pub fn enabled(&self) -> bool {
        self.enabled
    }

    pub fn port(&self) -> Option<u16> {
        self.port
    }

    pub fn allow_dangerous(&self) -> bool {
        self.allow_dangerous
    }

    pub fn parse(text: &str) -> Self {
        let mut config = Self::default();
        for line in text.lines() {
            let Some((key, value)) = line.split_once('=') else {
                continue;
            };
            let value = value.trim();
            match key.trim() {
                "MCP_ENABLED" => config.enabled = value.eq_ignore_ascii_case("true"),
                "MCP_PORT" => {
                    config.port = value.parse::<u16>().ok().filter(|port| *port > 0);
                }
                "MCP_ALLOW_DANGEROUS" => {
                    config.allow_dangerous = value.eq_ignore_ascii_case("true");
                }
                _ => {}
            }
        }
        config
    }

    pub async fn read(path: impl AsRef<Path>) -> Result<Self> {
        let path = path.as_ref();
        match tokio::fs::read_to_string(path).await {
            Ok(text) => Ok(Self::parse(&text)),
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => Ok(Self::default()),
            Err(error) => {
                Err(error).with_context(|| format!("failed to read MCP config: {}", path.display()))
            }
        }
    }

    pub async fn write(&self, path: impl AsRef<Path>) -> Result<()> {
        if self.port == Some(0) {
            bail!("MCP port must be in 1..=65535");
        }
        let path = path.as_ref();
        if let Some(parent) = path
            .parent()
            .filter(|parent| !parent.as_os_str().is_empty())
        {
            tokio::fs::create_dir_all(parent).await.with_context(|| {
                format!(
                    "failed to create MCP config directory: {}",
                    parent.display()
                )
            })?;
        }
        let text = format!(
            "MCP_ENABLED={}\nMCP_PORT={}\nMCP_ALLOW_DANGEROUS={}\n",
            self.enabled,
            self.port.map(|port| port.to_string()).unwrap_or_default(),
            self.allow_dangerous
        );
        tokio::fs::write(path, text)
            .await
            .with_context(|| format!("failed to write MCP config: {}", path.display()))
    }
}

/// Read the first non-empty `version = ...` value from an fnOS manifest.
pub fn read_manifest_version(path: impl AsRef<Path>) -> Option<String> {
    let text = fs::read_to_string(path).ok()?;
    parse_manifest_version(&text)
}

fn parse_manifest_version(text: &str) -> Option<String> {
    for line in text.lines() {
        let line = line.strip_prefix('\u{feff}').unwrap_or(line);
        let Some((key, value)) = line.split_once('=') else {
            continue;
        };
        if key.trim() != "version" {
            continue;
        }
        let value = value.trim();
        let value = if value.len() >= 2
            && ((value.starts_with('"') && value.ends_with('"'))
                || (value.starts_with('\'') && value.ends_with('\'')))
        {
            &value[1..value.len() - 1]
        } else {
            value
        };
        if !value.is_empty() {
            return Some(value.to_string());
        }
    }
    None
}

fn resolve_current_version(config_path: Option<&Path>) -> String {
    let mut candidates = Vec::new();
    if let Some(appdest) = std::env::var_os("TRIM_APPDEST") {
        if !appdest.is_empty() {
            candidates.push(PathBuf::from(appdest).join("manifest"));
        }
    }
    if let Some(config_path) = config_path {
        if let Some(parent) = config_path.parent() {
            candidates.push(parent.join("../manifest"));
            if let Some(app_root) = parent.parent() {
                candidates.push(app_root.join("manifest"));
            }
        }
    }
    candidates.push(PathBuf::from("/var/apps/qbittorrent/manifest"));

    for candidate in candidates {
        if let Some(version) = read_manifest_version(candidate) {
            return version;
        }
    }
    std::env::var("TRIM_APPVER")
        .ok()
        .map(|version| version.trim().to_string())
        .filter(|version| !version.is_empty())
        .unwrap_or_else(|| DEFAULT_VERSION.to_string())
}

/// Build the same `AlternativeUIEnabled|RootFolder` signature as the Python gateway.
pub fn ui_signature(config_path: Option<&Path>) -> String {
    config_path
        .and_then(|path| QbtConfig::load(path).ok())
        .map(|config| config.ui_signature())
        .unwrap_or_default()
}

fn current_arch() -> String {
    normalize_arch(std::env::consts::ARCH)
}

fn normalize_arch(arch: &str) -> String {
    match arch {
        "aarch64" | "arm64" | "armv8l" => "arm64",
        "x86_64" | "amd64" => "amd64",
        other => other,
    }
    .to_string()
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::{AtomicU64, Ordering};

    static NEXT_ID: AtomicU64 = AtomicU64::new(0);

    fn temp_path(label: &str) -> PathBuf {
        let id = NEXT_ID.fetch_add(1, Ordering::Relaxed);
        std::env::temp_dir().join(format!("qbt-gateway-{label}-{}-{id}", std::process::id()))
    }

    #[test]
    fn runtime_config_uses_defaults_and_supplied_addresses() {
        let config = RuntimeConfig::from_args(
            "/tmp/gateway.sock",
            "127.0.0.1",
            8080,
            Some(PathBuf::from("/tmp/qbt/config/qBittorrent.conf")),
        )
        .unwrap();
        assert_eq!(config.socket_path, "/tmp/gateway.sock");
        assert_eq!(config.target_host, "127.0.0.1");
        assert_eq!(config.initial_port, 8080);
        assert_eq!(
            config.config_path,
            Some(PathBuf::from("/tmp/qbt/config/qBittorrent.conf"))
        );
        assert_eq!(config.prefix, DEFAULT_PREFIX);
        assert_eq!(config.update_repo, DEFAULT_UPDATE_REPO);
        assert!(!config.current_version.is_empty());
        assert!(!config.current_arch.is_empty());
    }

    #[test]
    fn runtime_config_rejects_invalid_addresses() {
        assert!(RuntimeConfig::from_args("", "127.0.0.1", 8080, None).is_err());
        assert!(RuntimeConfig::from_args("/tmp/gateway.sock", "", 8080, None).is_err());
        assert!(RuntimeConfig::from_args("/tmp/gateway.sock", "127.0.0.1", 0, None).is_err());
    }

    #[test]
    fn mcp_config_parses_values_and_defaults() {
        let config = McpConfig::parse(
            "# comment\nMCP_ENABLED=TRUE\nMCP_PORT=18080\nMCP_ALLOW_DANGEROUS=true\nUNKNOWN=x\n",
        );
        assert!(config.enabled());
        assert_eq!(config.port(), Some(18080));
        assert!(config.allow_dangerous());

        let invalid = McpConfig::parse("MCP_ENABLED=yes\nMCP_PORT=70000\nMCP_ALLOW_DANGEROUS=1\n");
        assert!(!invalid.enabled);
        assert_eq!(invalid.port, None);
        assert!(!invalid.allow_dangerous);
    }

    #[tokio::test]
    async fn mcp_config_missing_file_uses_defaults() {
        let path = temp_path("missing-mcp.conf");
        assert_eq!(McpConfig::read(&path).await.unwrap(), McpConfig::default());
    }

    #[tokio::test]
    async fn mcp_config_write_and_read_round_trip() {
        let root = temp_path("mcp");
        let path = root.join("nested/mcp.conf");
        let config = McpConfig {
            enabled: true,
            port: Some(19090),
            allow_dangerous: false,
        };
        config.write(&path).await.unwrap();
        assert_eq!(McpConfig::read(&path).await.unwrap(), config);
        assert_eq!(
            fs::read_to_string(&path).unwrap(),
            "MCP_ENABLED=true\nMCP_PORT=19090\nMCP_ALLOW_DANGEROUS=false\n"
        );
        fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn manifest_parser_reads_only_the_version_key() {
        let text =
            "\u{feff}appname = qbittorrent\nversion_history = old\n version = 5.3.1.0 \ndesc = x\n";
        assert_eq!(parse_manifest_version(text).as_deref(), Some("5.3.1.0"));
        assert_eq!(
            parse_manifest_version("version = \"5.3.1.0\"\n").as_deref(),
            Some("5.3.1.0")
        );
        assert_eq!(parse_manifest_version("version =\n"), None);
    }

    #[test]
    fn manifest_version_is_read_from_disk() {
        let path = temp_path("manifest");
        fs::write(&path, "appname = qbittorrent\nversion = 5.3.1.0\n").unwrap();
        assert_eq!(read_manifest_version(&path).as_deref(), Some("5.3.1.0"));
        fs::remove_file(path).unwrap();
    }

    #[test]
    fn ui_signature_tracks_canonical_and_legacy_settings() {
        let path = temp_path("qBittorrent.conf");
        fs::write(
            &path,
            "[WebUI]\nAlternativeUIEnabled=true\nRootFolder=/ui/one\n",
        )
        .unwrap();
        let first = ui_signature(Some(&path));
        fs::write(
            &path,
            "[Preferences]\nWebUI\\AlternativeUIEnabled=false\nWebUI\\RootFolder=/ui/two\n",
        )
        .unwrap();
        let second = ui_signature(Some(&path));
        assert_eq!(first, "true|/ui/one");
        assert_eq!(second, "false|/ui/two");
        assert_ne!(first, second);
        assert_eq!(ui_signature(None), "");
        fs::remove_file(path).unwrap();
    }

    #[test]
    fn architecture_names_match_release_assets() {
        assert_eq!(normalize_arch("aarch64"), "arm64");
        assert_eq!(normalize_arch("x86_64"), "amd64");
    }
}
