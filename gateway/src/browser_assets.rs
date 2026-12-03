use serde_json::json;

const COMPAT_SCRIPT: &str = include_str!("../../app/ui/gateway/compat.js");
const SYS_LANG_TEMPLATE: &str = include_str!("../../app/ui/gateway/sys-lang.js");
const BOOT_PLACEHOLDER: &str = include_str!("../../app/ui/gateway/boot.html");
const INJECT_TEMPLATE: &str = include_str!("../../app/ui/gateway/inject.js");
const UPDATE_CHECK_JS: &str = include_str!("../../app/ui/update-check.js");

const SUPPORTED_LOCALES: &[&str] = &[
    "cs", "de", "en", "es", "fr", "hu", "it", "ja", "ko", "nl", "pl", "ru", "tr", "uk", "pt-BR",
    "ro-RO", "zh-Hans", "zh-Hant",
];

pub fn system_language_script(raw: &str) -> String {
    SYS_LANG_TEMPLATE
        .replace("__KEY__", &json!("vuetorrent_webuiSettings").to_string())
        .replace("__MARK__", &json!("qb_syslang").to_string())
        .replace("__LOCALES__", &json!(SUPPORTED_LOCALES).to_string())
        .replace("__RAW__", &json!(raw).to_string())
}

pub fn injection_script(version: &str, arch: &str, prefix: &str) -> String {
    let mut script = INJECT_TEMPLATE
        .replacen("%s", arch, 1)
        .replacen("%s", version, 1)
        .replacen("%s", prefix, 1)
        .replacen("%s", prefix, 1);
    script = script.replace("/* __QB_UPDATE_CHECK__ */", UPDATE_CHECK_JS);
    script
}

pub fn head_scripts(raw_language: &str, version: &str, arch: &str, prefix: &str) -> String {
    format!(
        "{}{}{}",
        system_language_script(raw_language),
        COMPAT_SCRIPT,
        injection_script(version, arch, prefix)
    )
}

pub fn api_token_script(token: &str) -> String {
    format!("<script>window.__qbtToken={};</script>", json!(token))
}

pub fn body_scripts(token: &str) -> String {
    format!("{}{}", api_token_script(token), BOOT_PLACEHOLDER)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn injection_replaces_all_placeholders() {
        let script = injection_script("5.3.1.1", "amd64", "/app/qbittorrent");
        assert!(!script.contains("%s"));
        assert!(!script.contains("__QB_UPDATE_CHECK__"));
        assert!(script.contains("5.3.1.1"));
        assert!(script.contains("/app/qbittorrent"));
    }

    #[test]
    fn language_script_replaces_all_placeholders() {
        let script = system_language_script("zh-CN");
        assert!(!script.contains("__KEY__"));
        assert!(!script.contains("__MARK__"));
        assert!(!script.contains("__LOCALES__"));
        assert!(!script.contains("__RAW__"));
    }
}
