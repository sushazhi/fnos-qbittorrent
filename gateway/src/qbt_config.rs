//! Parser and safe updater for qBittorrent.conf.

use anyhow::{Context, Result};
use std::fs;
use std::path::Path;
use thiserror::Error;

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct QbtConfig {
    text: String,
    port: Option<u16>,
    api_key: String,
    alternative_ui_enabled: Option<String>,
    root_folder: String,
}

#[derive(Debug, Error, PartialEq, Eq)]
pub enum UpdateError {
    #[error("configuration key is empty")]
    EmptyKey,
    #[error("configuration key contains invalid characters")]
    InvalidKey,
    #[error("configuration key was not found and its section is unknown")]
    UnknownKey,
    #[error("configuration value contains CR, LF, or NUL")]
    InvalidValue,
}

impl QbtConfig {
    pub fn parse(text: &str) -> Self {
        let mut section = String::new();
        let (mut canonical_port, mut legacy_port) = (None, None);
        let (mut canonical_api_key, mut canonical_web_api_key) = (None, None);
        let (mut legacy_api_key, mut legacy_web_api_key) = (None, None);
        let (mut canonical_alt_ui, mut legacy_alt_ui) = (None, None);
        let (mut canonical_root, mut legacy_root) = (None, None);

        for line in text.split_inclusive('\n') {
            let content = line_content(line);
            if let Some(name) = section_name(content) {
                section = name.to_string();
                continue;
            }
            let Some((key, value)) = assignment(content) else {
                continue;
            };

            if section == "WebUI" {
                match key {
                    "Port" => {
                        canonical_port.get_or_insert(value);
                    }
                    "APIKey" => {
                        canonical_api_key.get_or_insert(value);
                    }
                    "WebAPIKey" => {
                        canonical_web_api_key.get_or_insert(value);
                    }
                    "AlternativeUIEnabled" => {
                        canonical_alt_ui.get_or_insert(value);
                    }
                    "RootFolder" => {
                        canonical_root.get_or_insert(value);
                    }
                    _ => {}
                }
            }

            if let Some(legacy_key) = key.strip_prefix("WebUI\\") {
                match legacy_key {
                    "Port" => {
                        legacy_port.get_or_insert(value);
                    }
                    "APIKey" => {
                        legacy_api_key.get_or_insert(value);
                    }
                    "WebAPIKey" => {
                        legacy_web_api_key.get_or_insert(value);
                    }
                    "AlternativeUIEnabled" => {
                        legacy_alt_ui.get_or_insert(value);
                    }
                    "RootFolder" => {
                        legacy_root.get_or_insert(value);
                    }
                    _ => {}
                }
            }
        }

        let port = canonical_port
            .or(legacy_port)
            .and_then(|value| value.parse::<u16>().ok())
            .filter(|port| *port > 0);
        let api_key = canonical_api_key
            .or(canonical_web_api_key)
            .or(legacy_api_key)
            .or(legacy_web_api_key)
            .unwrap_or_default()
            .to_string();
        let alternative_ui_enabled = canonical_alt_ui.or(legacy_alt_ui).map(str::to_string);
        let root_folder = canonical_root
            .or(legacy_root)
            .unwrap_or_default()
            .to_string();

        Self {
            text: text.to_string(),
            port,
            api_key,
            alternative_ui_enabled,
            root_folder,
        }
    }

    pub fn load(path: &Path) -> Result<Self> {
        Self::read(path)
    }

    pub fn read(path: impl AsRef<Path>) -> Result<Self> {
        let path = path.as_ref();
        let text = fs::read_to_string(path)
            .with_context(|| format!("failed to read qBittorrent config: {}", path.display()))?;
        Ok(Self::parse(&text))
    }

    pub fn as_str(&self) -> &str {
        &self.text
    }

    pub fn port(&self) -> Option<u16> {
        self.port
    }

    pub fn api_key(&self) -> Option<&str> {
        (!self.api_key.is_empty()).then_some(self.api_key.as_str())
    }

    pub fn alternative_ui(&self) -> Option<bool> {
        self.alternative_ui_enabled.as_deref().and_then(parse_bool)
    }

    pub fn root_folder(&self) -> Option<&str> {
        (!self.root_folder.is_empty()).then_some(self.root_folder.as_str())
    }

    /// Signature used to invalidate cached HTML when UI selection changes.
    pub fn ui_signature(&self) -> String {
        format!(
            "{}|{}",
            self.alternative_ui_enabled.as_deref().unwrap_or_default(),
            self.root_folder
        )
    }

    /// Update a configuration key and return the resulting configuration text.
    ///
    /// Bare keys and `WebUI\` keys target `[WebUI]`; both canonical and
    /// historical WebUI forms are updated. `Session\` keys target
    /// `[BitTorrent]`, while `Downloads\` and `General\` keys target
    /// `[Preferences]`. Other already-present keys are updated in place.
    /// Keys and values containing CR, LF, or NUL are rejected.
    pub fn update_text(
        text: &str,
        key: &str,
        value: &str,
    ) -> std::result::Result<String, UpdateError> {
        validate_key(key)?;
        validate_value(value)?;

        let webui_key = key.strip_prefix("WebUI\\");
        let (lookup_key, match_legacy_webui) = match webui_key {
            Some(key) => (key, true),
            None if !key.contains('\\') => (key, true),
            None => (key, false),
        };
        let target_section = target_section(key, webui_key);
        let legacy_key = match_legacy_webui.then(|| format!("WebUI\\{lookup_key}"));
        let lines: Vec<&str> = text.split_inclusive('\n').collect();
        let mut output: Vec<String> = lines.iter().map(|line| (*line).to_string()).collect();
        let mut section = String::new();
        let mut found = false;

        for (index, line) in lines.iter().enumerate() {
            let content = line_content(line);
            if let Some(name) = section_name(content) {
                section = name.to_string();
                continue;
            }
            let Some((existing_key, _)) = assignment(content) else {
                continue;
            };
            let canonical_match =
                target_section == Some("WebUI") && section == "WebUI" && existing_key == lookup_key;
            let legacy_match = legacy_key.as_deref() == Some(existing_key);
            let named_match = target_section.is_none()
                || (target_section.is_some_and(|target| target != "WebUI")
                    && section == target_section.unwrap_or_default());
            let key_match = if match_legacy_webui {
                canonical_match || legacy_match
            } else {
                named_match && existing_key == lookup_key
            };
            if key_match {
                output[index] = format!("{existing_key}={value}{}", line_ending(line));
                found = true;
            }
        }

        if found {
            return Ok(output.concat());
        }

        let Some(insert_section) = target_section else {
            return Err(UpdateError::UnknownKey);
        };
        let newline = detect_newline(text);
        if let Some((body_start, body_end)) = section_bounds(&lines, insert_section) {
            let mut insertion = body_end;
            while insertion > body_start && lines[insertion - 1].trim().is_empty() {
                insertion -= 1;
            }
            if insertion > 0 && line_ending(&output[insertion - 1]).is_empty() {
                output[insertion - 1].push_str(newline);
            }
            let mut new_line = format!("{lookup_key}={value}");
            if insertion < output.len() || text.ends_with('\n') || text.ends_with('\r') {
                new_line.push_str(newline);
            }
            output.insert(insertion, new_line);
            return Ok(output.concat());
        }

        let mut output = text.to_string();
        if !output.is_empty() {
            if !output.ends_with('\n') && !output.ends_with('\r') {
                output.push_str(newline);
            }
            output.push_str(newline);
        }
        output.push('[');
        output.push_str(insert_section);
        output.push(']');
        output.push_str(newline);
        output.push_str(lookup_key);
        output.push('=');
        output.push_str(value);
        output.push_str(newline);
        Ok(output)
    }

    /// Update this configuration in place.
    pub fn update(&mut self, key: &str, value: &str) -> std::result::Result<(), UpdateError> {
        let updated = Self::update_text(&self.text, key, value)?;
        self.text = updated;
        *self = Self::parse(&self.text);
        Ok(())
    }

    /// Async, injection-safe configuration update used by HTTP handlers.
    pub async fn set_value(path: &Path, key: &str, value: &str) -> Result<()> {
        let text = tokio::fs::read_to_string(path)
            .await
            .with_context(|| format!("failed to read qBittorrent config: {}", path.display()))?;
        let updated = Self::update_text(&text, key, value)?;
        tokio::fs::write(path, updated)
            .await
            .with_context(|| format!("failed to write qBittorrent config: {}", path.display()))?;
        Ok(())
    }
}

fn target_section(key: &str, webui_key: Option<&str>) -> Option<&'static str> {
    if webui_key.is_some() || !key.contains('\\') {
        Some("WebUI")
    } else {
        match key.split_once('\\').map(|(prefix, _)| prefix) {
            Some("Session" | "Bittorrent") => Some("BitTorrent"),
            Some(
                "Downloads" | "General" | "Connection" | "DNS" | "Proxy" | "RSS" | "Seeding"
                | "Speed" | "UI",
            ) => Some("Preferences"),
            _ => None,
        }
    }
}

fn validate_key(key: &str) -> std::result::Result<(), UpdateError> {
    if key.is_empty() {
        return Err(UpdateError::EmptyKey);
    }
    let logical_key = key.strip_prefix("WebUI\\").unwrap_or(key);
    if logical_key.is_empty()
        || key.chars().any(|character| {
            character.is_control()
                || character.is_whitespace()
                || matches!(character, '=' | '[' | ']')
        })
    {
        return Err(UpdateError::InvalidKey);
    }
    Ok(())
}

fn validate_value(value: &str) -> std::result::Result<(), UpdateError> {
    if value.contains(['\r', '\n', '\0']) {
        Err(UpdateError::InvalidValue)
    } else {
        Ok(())
    }
}

fn parse_bool(value: &str) -> Option<bool> {
    if value.eq_ignore_ascii_case("true") {
        Some(true)
    } else if value.eq_ignore_ascii_case("false") {
        Some(false)
    } else {
        None
    }
}

fn line_content(line: &str) -> &str {
    if let Some(content) = line.strip_suffix("\r\n") {
        content
    } else {
        line.strip_suffix('\n').unwrap_or(line)
    }
}

fn line_ending(line: &str) -> &str {
    if line.ends_with("\r\n") {
        "\r\n"
    } else if line.ends_with('\n') {
        "\n"
    } else {
        ""
    }
}

fn detect_newline(text: &str) -> &'static str {
    if text.contains("\r\n") { "\r\n" } else { "\n" }
}

fn section_name(content: &str) -> Option<&str> {
    let trimmed = content.trim();
    let inner = trimmed.strip_prefix('[')?.strip_suffix(']')?;
    Some(inner.trim())
}

fn assignment(content: &str) -> Option<(&str, &str)> {
    let (key, value) = content.split_once('=')?;
    Some((key.trim(), value.trim()))
}

fn section_bounds(lines: &[&str], wanted: &str) -> Option<(usize, usize)> {
    let header = lines
        .iter()
        .position(|line| section_name(line_content(line)) == Some(wanted))?;
    let end = (header + 1..lines.len())
        .find(|index| section_name(line_content(lines[*index])).is_some())
        .unwrap_or(lines.len());
    Some((header + 1, end))
}

#[cfg(test)]
mod tests {
    use super::*;

    const CANONICAL: &str = "[BitTorrent]\nSession\\Port=6881\n\n[WebUI]\nPort=9090\nAPIKey=canonical-key\nWebAPIKey=older-key\nAlternativeUIEnabled=true\nRootFolder=/ui/vuetorrent\n\n[Application]\nFileLogger\\Backup=true\n";
    const LEGACY: &str = "[Preferences]\nWebUI\\Port=7777\nWebUI\\APIKey=legacy-key\nWebUI\\AlternativeUIEnabled=false\nWebUI\\RootFolder=/legacy/ui\n";

    #[test]
    fn parses_canonical_webui_keys() {
        let config = QbtConfig::parse(CANONICAL);
        assert_eq!(config.port(), Some(9090));
        assert_eq!(config.api_key(), Some("canonical-key"));
        assert_eq!(config.alternative_ui(), Some(true));
        assert_eq!(config.root_folder(), Some("/ui/vuetorrent"));
        assert_eq!(config.ui_signature(), "true|/ui/vuetorrent");
    }

    #[test]
    fn parses_legacy_keys_and_rejects_invalid_ports() {
        let config = QbtConfig::parse(LEGACY);
        assert_eq!(config.port(), Some(7777));
        assert_eq!(config.api_key(), Some("legacy-key"));
        assert_eq!(config.alternative_ui(), Some(false));
        assert_eq!(config.root_folder(), Some("/legacy/ui"));

        for value in ["0", "65536", "not-a-port"] {
            let config = QbtConfig::parse(&format!("[WebUI]\nPort={value}\n"));
            assert_eq!(config.port(), None);
        }
    }

    #[test]
    fn canonical_section_takes_precedence_over_legacy_keys() {
        let config = QbtConfig::parse(&format!("{LEGACY}\n{CANONICAL}"));
        assert_eq!(config.port(), Some(9090));
        assert_eq!(config.api_key(), Some("canonical-key"));
        assert_eq!(config.alternative_ui(), Some(true));
        assert_eq!(config.root_folder(), Some("/ui/vuetorrent"));
    }

    #[test]
    fn updates_canonical_and_legacy_forms_without_losing_crlf() {
        let input = "[Preferences]\r\nWebUI\\Port=7000\r\n[WebUI]\r\nPort=8080\r\nOther=value\r\n[Application]\r\nA=b\r\n";
        let updated = QbtConfig::update_text(input, "Port", "9090").unwrap();
        assert!(updated.contains("WebUI\\Port=9090\r\n"));
        assert!(updated.contains("Port=9090\r\n"));
        assert!(!updated.contains("Port=7000"));
        assert!(!updated.contains("Port=8080"));
        assert!(updated.contains("Other=value\r\n"));
        assert!(updated.contains("A=b\r\n"));
    }

    #[test]
    fn inserts_missing_key_into_existing_webui_section() {
        let input = "[WebUI]\nPort=8080\n\n[Application]\nA=b\n";
        let updated = QbtConfig::update_text(input, "APIKey", "new=key").unwrap();
        assert!(updated.contains("[WebUI]\nPort=8080\nAPIKey=new=key\n\n[Application]"));
        assert_eq!(updated.matches("[WebUI]").count(), 1);
    }

    #[test]
    fn creates_webui_section_when_missing() {
        let updated = QbtConfig::update_text("[Preferences]\nA=b", "Port", "9090").unwrap();
        assert!(updated.contains("[Preferences]\nA=b\n\n[WebUI]\nPort=9090\n"));
        assert_eq!(QbtConfig::parse(&updated).port(), Some(9090));
    }

    #[test]
    fn updates_save_paths_in_their_original_sections() {
        let input = "[BitTorrent]\nSession\\DefaultSavePath=/old\nSession\\Port=6881\n[Preferences]\nDownloads\\SavePath=/old-downloads\nGeneral\\Locale=en\n[WebUI]\nPort=8080\n";
        let updated =
            QbtConfig::update_text(input, "Session\\DefaultSavePath", "/new path/with spaces")
                .unwrap();
        let updated =
            QbtConfig::update_text(&updated, "Downloads\\SavePath", "/new-downloads").unwrap();

        assert!(updated.contains("[BitTorrent]\nSession\\DefaultSavePath=/new path/with spaces\n"));
        assert!(updated.contains("[Preferences]\nDownloads\\SavePath=/new-downloads\n"));
        assert!(updated.contains("Session\\Port=6881"));
        assert!(updated.contains("General\\Locale=en"));
        assert!(updated.contains("[WebUI]\nPort=8080"));
    }

    #[test]
    fn update_refreshes_parsed_values() {
        let mut config = QbtConfig::parse(CANONICAL);
        config.update("WebUI\\Port", "9999").unwrap();
        assert_eq!(config.port(), Some(9999));
        assert!(config.as_str().contains("Port=9999"));
    }

    #[test]
    fn update_rejects_configuration_injection() {
        for key in [
            "Port\rInjected",
            "Port\nInjected",
            "Port\0",
            "Port=evil",
            "",
        ] {
            assert!(QbtConfig::update_text(CANONICAL, key, "9090").is_err());
        }
        for value in ["9090\rInjected=true", "9090\nInjected=true", "9090\0"] {
            assert!(QbtConfig::update_text(CANONICAL, "Port", value).is_err());
        }
    }

    #[test]
    fn ui_signature_changes_with_ui_settings() {
        let first = QbtConfig::parse(CANONICAL);
        let second = QbtConfig::parse(
            &CANONICAL
                .replace("true", "false")
                .replace("/vuetorrent", "/native"),
        );
        assert_ne!(first.ui_signature(), second.ui_signature());
    }

    #[tokio::test]
    async fn async_set_value_writes_safely() {
        let path = std::env::temp_dir().join(format!(
            "qbt-gateway-config-{}-{}.conf",
            std::process::id(),
            std::time::SystemTime::now()
                .duration_since(std::time::UNIX_EPOCH)
                .unwrap()
                .as_nanos()
        ));
        tokio::fs::write(&path, CANONICAL).await.unwrap();
        QbtConfig::set_value(&path, "Port", "9999").await.unwrap();
        assert_eq!(QbtConfig::load(&path).unwrap().port(), Some(9999));
        assert!(
            QbtConfig::set_value(&path, "Port", "9999\n[WebUI]\nPort=1")
                .await
                .is_err()
        );
        assert_eq!(QbtConfig::load(&path).unwrap().port(), Some(9999));
        tokio::fs::remove_file(&path).await.unwrap();
    }
}
