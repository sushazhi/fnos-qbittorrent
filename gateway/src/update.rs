//! GitHub release discovery and fail-closed FPK update downloads.
//!
//! The installer only consumes files returned by [`UpdateManager::download_path`].
//! A file is published there only after its size, SHA-256, archive structure
//! and manifest have all been validated.

use anyhow::{Context, Result, anyhow, bail};
use flate2::read::DeflateDecoder;
use futures_util::StreamExt;
use regex::Regex;
use reqwest::Client;
use serde::{Deserialize, Serialize};
use serde_json::Value;
use sha2::{Digest, Sha256};
use std::{
    cmp::Ordering,
    fs::{self, File, OpenOptions},
    io::{self, Read},
    path::{Component, Path, PathBuf},
    sync::{
        Arc, Mutex,
        atomic::{AtomicBool, Ordering as AtomicOrdering},
    },
    time::{Duration, Instant},
};
use tar::Archive;
use tokio::{io::AsyncWriteExt, task::JoinHandle, time::timeout};
use url::Url;

const UPDATE_REPO: &str = "sushazhi/fnos-qbittorrent";
const UPDATE_API: &str = "https://api.github.com";
const UPDATE_MIRRORS: &[&str] = &[
    "https://gh-proxy.com/",
    "https://v4.gh-proxy.org/",
    "https://ghfast.top/",
    "https://ghproxy.imciel.com/",
];
const FPK_MAX_SIZE: u64 = 100 * 1024 * 1024;
const DOWNLOAD_TIMEOUT: Duration = Duration::from_secs(120);
const DIRECT_PROBE_TIMEOUT: Duration = Duration::from_secs(15);
const MIRROR_PROBE_TIMEOUT: Duration = Duration::from_secs(30);
const IDLE_READ_TIMEOUT: Duration = Duration::from_secs(30);
const CHECK_TIMEOUT: Duration = Duration::from_secs(15);
const CHECK_CACHE_TTL: Duration = Duration::from_secs(300);
const MAX_MANIFEST_SIZE: usize = 1024 * 1024;
const MAX_ARCHIVE_MEMBER_SIZE: u64 = 512 * 1024 * 1024;
const MAX_CHECKSUM_SIZE: u64 = 1024 * 1024;
const USER_AGENT: &str = "fnos-qbittorrent-updater";
const APP_NAME: &str = "qbittorrent";

#[derive(Debug, Clone, Default, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct UpdateInfo {
    pub success: bool,
    pub current_version: String,
    pub latest_version: String,
    pub has_update: bool,
    pub changelog: String,
    pub published_at: String,
    pub release_url: String,
    pub fpk_url: String,
    pub arch: String,
    pub message: String,
    #[serde(default)]
    pub fpk_size: u64,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub digest: Option<String>,
}

#[derive(Debug, Clone, Serialize, Default, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub struct UpdateStatus {
    #[serde(default)]
    pub success: bool,
    pub updating: bool,
    pub progress: u8,
    pub message: String,
    #[serde(default)]
    pub latest_version: String,
    #[serde(default)]
    pub fpk_filename: String,
    #[serde(default)]
    pub download_url: String,
    #[serde(default)]
    pub release_url: String,
    #[serde(default)]
    pub downloaded_bytes: u64,
    #[serde(default)]
    pub total_bytes: u64,
}

#[derive(Debug, Clone)]
struct ReleaseInfo {
    version: String,
    changelog: String,
    published_at: String,
    release_url: String,
    asset_name: String,
    download_url: String,
    size: u64,
    digest: Option<String>,
    checksum_url: Option<String>,
}

#[derive(Clone)]
struct CachedRelease {
    expires: Instant,
    release: ReleaseInfo,
}

struct StartingGuard(Arc<AtomicBool>);

impl Drop for StartingGuard {
    fn drop(&mut self) {
        self.0.store(false, AtomicOrdering::Release);
    }
}

/// Thread-safe update checker/downloader. `start_download` returns immediately;
/// callers poll [`Self::status`] until `updating` becomes false.
#[derive(Clone)]
pub struct UpdateManager {
    _config_path: Option<PathBuf>,
    current_version: String,
    current_arch: String,
    update_dir: PathBuf,
    client: Client,
    state: Arc<Mutex<UpdateStatus>>,
    cached_release: Arc<tokio::sync::Mutex<Option<CachedRelease>>>,
    download_path: Arc<Mutex<Option<PathBuf>>>,
    download_task: Arc<tokio::sync::Mutex<Option<JoinHandle<()>>>>,
    starting: Arc<AtomicBool>,
}

impl UpdateManager {
    pub fn new(
        config_path: Option<PathBuf>,
        current_version: String,
        current_arch: String,
    ) -> Self {
        let update_dir = config_path
            .as_ref()
            .and_then(|path| path.parent())
            .map(|parent| parent.join(".update"))
            .unwrap_or_else(|| PathBuf::from("/tmp/qbittorrent-update"));
        let client = Client::builder()
            .connect_timeout(Duration::from_secs(30))
            .build()
            .expect("building reqwest client must succeed");
        Self {
            _config_path: config_path,
            current_version,
            current_arch: normalize_arch(&current_arch)
                .map(str::to_string)
                .unwrap_or(current_arch),
            update_dir,
            client,
            state: Arc::new(Mutex::new(UpdateStatus::default())),
            cached_release: Arc::new(tokio::sync::Mutex::new(None)),
            download_path: Arc::new(Mutex::new(None)),
            download_task: Arc::new(tokio::sync::Mutex::new(None)),
            starting: Arc::new(AtomicBool::new(false)),
        }
    }

    /// Query GitHub's latest stable release and select the matching architecture.
    pub async fn check(&self) -> Result<UpdateInfo> {
        let arch = normalize_arch(&self.current_arch)
            .ok_or_else(|| anyhow!("不支持的架构: {}", self.current_arch))?;
        let release = self.get_release(false).await?;
        let has_update = has_update(&self.current_version, &release.version);
        let info = UpdateInfo {
            success: true,
            current_version: self.current_version.clone(),
            latest_version: release.version.clone(),
            has_update,
            changelog: release.changelog.clone(),
            published_at: release.published_at.clone(),
            release_url: release.release_url.clone(),
            fpk_url: release.download_url.clone(),
            arch: arch.to_string(),
            message: if has_update {
                "发现新版本"
            } else {
                "已是最新版本"
            }
            .to_string(),
            fpk_size: release.size,
            digest: release.digest.clone(),
        };
        let mut cached = self.cached_release.lock().await;
        *cached = Some(CachedRelease {
            expires: Instant::now() + CHECK_CACHE_TTL,
            release,
        });
        Ok(info)
    }

    /// Start a background download. A completed, validated FPK can then be served
    /// through [`Self::download_path`].
    pub async fn start_download(&self) -> Result<()> {
        if self
            .starting
            .compare_exchange(false, true, AtomicOrdering::AcqRel, AtomicOrdering::Acquire)
            .is_err()
        {
            bail!("正在准备更新，请稍候");
        }
        let _starting_guard = StartingGuard(self.starting.clone());

        let mut task_slot = self.download_task.lock().await;
        if let Some(task) = task_slot.as_ref()
            && task.is_finished()
        {
            *task_slot = None;
        }
        if self.lock_state().updating {
            bail!("正在更新中，请稍候");
        }
        let release = self.get_release(false).await?;
        let filename = safe_asset_filename(&release.asset_name)?;
        let mut status = UpdateStatus {
            updating: true,
            message: "正在准备更新...".to_string(),
            latest_version: release.version.clone(),
            fpk_filename: filename.clone(),
            release_url: release.release_url.clone(),
            ..UpdateStatus::default()
        };
        *self.lock_state() = status.clone();
        *self.lock_download_path() = None;

        let manager = self.clone();
        *task_slot = Some(tokio::spawn(async move {
            if let Err(error) = manager.run_download(release, &mut status).await {
                let mut state = manager.lock_state();
                state.updating = false;
                state.success = false;
                state.progress = 0;
                state.downloaded_bytes = 0;
                state.total_bytes = 0;
                state.message = format!("更新失败: {error:#}");
            }
        }));
        Ok(())
    }

    pub fn status(&self) -> UpdateStatus {
        self.lock_state().clone()
    }

    /// Only returns a path after atomic publication and all validation succeeded.
    pub fn download_path(&self) -> Option<PathBuf> {
        self.lock_download_path().clone()
    }

    fn lock_state(&self) -> std::sync::MutexGuard<'_, UpdateStatus> {
        self.state.lock().unwrap_or_else(|error| error.into_inner())
    }

    fn lock_download_path(&self) -> std::sync::MutexGuard<'_, Option<PathBuf>> {
        self.download_path
            .lock()
            .unwrap_or_else(|error| error.into_inner())
    }

    async fn get_release(&self, force: bool) -> Result<ReleaseInfo> {
        if !force {
            let cached = self.cached_release.lock().await;
            if let Some(cached) = cached.as_ref()
                && cached.expires > Instant::now()
            {
                return Ok(cached.release.clone());
            }
        }
        let release = self.fetch_latest_release().await?;
        *self.cached_release.lock().await = Some(CachedRelease {
            expires: Instant::now() + CHECK_CACHE_TTL,
            release: release.clone(),
        });
        Ok(release)
    }

    async fn fetch_latest_release(&self) -> Result<ReleaseInfo> {
        let url = format!("{UPDATE_API}/repos/{UPDATE_REPO}/releases/latest");
        let response = timeout(
            CHECK_TIMEOUT,
            self.client
                .get(&url)
                .header("User-Agent", USER_AGENT)
                .header("Accept", "application/vnd.github+json")
                .send(),
        )
        .await
        .context("检测更新超时")?
        .context("检测更新请求失败")?;
        let response = ensure_success(response).await?;
        let body = response.text().await.context("读取 GitHub 更新信息失败")?;
        let json: Value = serde_json::from_str(&body).context("GitHub 更新信息不是有效 JSON")?;
        let version = json
            .get("tag_name")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|value| !value.is_empty())
            .ok_or_else(|| anyhow!("GitHub release 缺少 tag_name"))?
            .trim_start_matches('v')
            .to_string();
        validate_version(&version)?;

        let arch = normalize_arch(&self.current_arch)
            .ok_or_else(|| anyhow!("不支持的架构: {}", self.current_arch))?;
        let suffix = format!("-{arch}.fpk");
        let assets = json
            .get("assets")
            .and_then(Value::as_array)
            .ok_or_else(|| anyhow!("GitHub release 缺少 assets"))?;
        let asset = assets
            .iter()
            .find(|asset| {
                asset
                    .get("name")
                    .and_then(Value::as_str)
                    .is_some_and(|name| {
                        name.to_ascii_lowercase().contains(APP_NAME)
                            && name.to_ascii_lowercase().ends_with(&suffix)
                    })
            })
            .ok_or_else(|| anyhow!("未找到适用于 {arch} 的 qBittorrent FPK 更新包"))?;
        let asset_name = asset
            .get("name")
            .and_then(Value::as_str)
            .ok_or_else(|| anyhow!("更新包缺少名称"))?
            .to_string();
        safe_asset_filename(&asset_name)?;
        validate_filename_metadata(&asset_name, &version, arch)?;
        let download_url = asset
            .get("browser_download_url")
            .and_then(Value::as_str)
            .ok_or_else(|| anyhow!("更新包缺少下载地址"))?;
        validate_https_url(download_url)?;
        let size = asset.get("size").and_then(Value::as_u64).unwrap_or(0);
        if size > FPK_MAX_SIZE {
            bail!("更新包过大: {size} 字节，上限为 {FPK_MAX_SIZE} 字节");
        }
        let digest = asset
            .get("digest")
            .and_then(Value::as_str)
            .filter(|value| !value.trim().is_empty())
            .map(parse_sha256_digest)
            .transpose()?;
        let checksum_candidates = [
            format!("{asset_name}.sha256"),
            "SHA256SUMS".to_string(),
            "sha256sums.txt".to_string(),
            "checksums.txt".to_string(),
        ];
        let checksum_url = assets.iter().find_map(|candidate| {
            let name = candidate.get("name")?.as_str()?;
            if !checksum_candidates
                .iter()
                .any(|wanted| wanted.eq_ignore_ascii_case(name))
            {
                return None;
            }
            let url = candidate.get("browser_download_url")?.as_str()?;
            validate_https_url(url).ok()?;
            Some(url.to_string())
        });
        let release_url: String = json
            .get("html_url")
            .and_then(Value::as_str)
            .filter(|url| validate_https_url(url).is_ok())
            .map(str::to_string)
            .unwrap_or_else(|| format!("https://github.com/{UPDATE_REPO}/releases/latest"));
        Ok(ReleaseInfo {
            version,
            changelog: json
                .get("body")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string(),
            published_at: json
                .get("published_at")
                .and_then(Value::as_str)
                .unwrap_or_default()
                .to_string(),
            release_url,
            asset_name,
            download_url: download_url.to_string(),
            size,
            digest,
            checksum_url,
        })
    }

    async fn run_download(&self, release: ReleaseInfo, status: &mut UpdateStatus) -> Result<()> {
        prepare_private_update_dir(&self.update_dir)?;
        let final_path = self
            .update_dir
            .join(safe_asset_filename(&release.asset_name)?);
        let part_path = self.update_dir.join(format!("{}.part", release.asset_name));
        let _ = fs::remove_file(&part_path);
        let expected_sha256 = match &release.digest {
            Some(digest) => Some(digest.clone()),
            None => match &release.checksum_url {
                Some(url) => {
                    Some(fetch_sha256_checksum(&self.client, url, &release.asset_name).await?)
                }
                // Older releases may not publish a digest. Keep direct GitHub
                // downloads working, but never send an unverified package to a mirror.
                None => None,
            },
        };

        let mut urls = vec![release.download_url.clone()];
        if expected_sha256.is_some() {
            urls.extend(
                UPDATE_MIRRORS
                    .iter()
                    .map(|mirror| format!("{mirror}{}", release.download_url)),
            );
        }
        let mut failures = Vec::new();
        for (index, url) in urls.iter().enumerate() {
            validate_https_url(url)?;
            let direct = index == 0;
            let label = if direct {
                "直连 GitHub".to_string()
            } else {
                let host = UPDATE_MIRRORS[index - 1].trim_end_matches('/');
                format!("加速源 {}/{}（{host}）", index, UPDATE_MIRRORS.len())
            };
            status.message = format!("正在通过{label}下载更新包...");
            status.progress = 10;
            status.downloaded_bytes = 0;
            status.total_bytes = release.size;
            *self.lock_state() = status.clone();
            match timeout(
                DOWNLOAD_TIMEOUT,
                download_once(
                    &self.client,
                    url,
                    &part_path,
                    release.size,
                    expected_sha256.as_deref(),
                    if direct {
                        DIRECT_PROBE_TIMEOUT
                    } else {
                        MIRROR_PROBE_TIMEOUT
                    },
                    &label,
                    status,
                    &self.state,
                ),
            )
            .await
            {
                Ok(Ok(actual_size)) => {
                    status.message = "下载完成，正在校验更新包完整性...".to_string();
                    status.progress = 95;
                    status.downloaded_bytes = actual_size;
                    *self.lock_state() = status.clone();
                    let metadata = validate_fpk(&part_path)?;
                    validate_manifest(
                        &metadata.manifest,
                        APP_NAME,
                        &release.version,
                        &self.current_arch,
                    )?;
                    let actual_size = fs::metadata(&part_path)
                        .context("读取下载文件元数据失败")?
                        .len();
                    if release.size != 0 && actual_size != release.size {
                        bail!(
                            "文件大小不匹配: 期望 {} 字节, 实际 {actual_size} 字节",
                            release.size
                        );
                    }
                    fs::rename(&part_path, &final_path)
                        .with_context(|| format!("原子发布更新包失败: {}", final_path.display()))?;
                    *self.lock_download_path() = Some(final_path);
                    status.updating = false;
                    status.success = true;
                    status.progress = 100;
                    status.download_url = "/app/qbittorrent/api/update/download".to_string();
                    status.message = format!(
                        "已通过「{label}」下载并校验完成。请下载 FPK，并在 应用中心 → 手动安装 中上传。"
                    );
                    *self.lock_state() = status.clone();
                    return Ok(());
                }
                Ok(Err(error)) => {
                    let _ = fs::remove_file(&part_path);
                    failures.push(format!("{label}失败: {error:#}"));
                }
                Err(_) => {
                    let _ = fs::remove_file(&part_path);
                    failures.push(format!("{label}失败: 下载超时（超过 120 秒）"));
                }
            }
        }
        bail!(
            "{}。请前往 {} 手动下载 FPK 后上传安装",
            failures.join("；"),
            status.release_url
        );
    }
}

async fn ensure_success(response: reqwest::Response) -> Result<reqwest::Response> {
    let status = response.status();
    if status.is_success() {
        Ok(response)
    } else {
        Err(anyhow!(
            "HTTP {} {}",
            status.as_u16(),
            status.canonical_reason().unwrap_or("错误")
        ))
    }
}

fn normalize_arch(arch: &str) -> Option<&'static str> {
    match arch.trim().to_ascii_lowercase().as_str() {
        "arm64" | "aarch64" | "armv8l" => Some("arm64"),
        "amd64" | "x86_64" | "x64" => Some("amd64"),
        _ => None,
    }
}

fn validate_version(version: &str) -> Result<()> {
    let version = version.trim().trim_start_matches('v');
    let core = version.split(['-', '+']).next().unwrap_or_default();
    if core.is_empty()
        || !core
            .split('.')
            .all(|part| !part.is_empty() && part.bytes().all(|byte| byte.is_ascii_digit()))
    {
        bail!("无效的版本号: {version}");
    }
    Ok(())
}

/// Return true only when `latest` is strictly newer than `current`.
pub fn has_update(current: &str, latest: &str) -> bool {
    compare_versions(latest, current) == Ordering::Greater
}

/// Compare dotted release versions, including SemVer prerelease precedence.
/// Missing numeric components compare as zero; unknown formats fall back to
/// lexical ordering rather than panicking on untrusted release metadata.
pub fn compare_versions(left: &str, right: &str) -> Ordering {
    let left = left.trim().trim_start_matches('v');
    let right = right.trim().trim_start_matches('v');
    let valid = |value: &str| {
        let core = value.split(['-', '+']).next().unwrap_or_default();
        !core.is_empty()
            && core
                .split('.')
                .all(|part| !part.is_empty() && part.bytes().all(|byte| byte.is_ascii_digit()))
    };
    if !valid(left) || !valid(right) {
        return left.cmp(right);
    }
    let (left_core, left_pre) = split_version(left);
    let (right_core, right_pre) = split_version(right);
    let left_parts = left_core.split('.').collect::<Vec<_>>();
    let right_parts = right_core.split('.').collect::<Vec<_>>();
    for index in 0..left_parts.len().max(right_parts.len()) {
        let a = left_parts.get(index).copied().unwrap_or("0");
        let b = right_parts.get(index).copied().unwrap_or("0");
        let a = a.trim_start_matches('0');
        let b = b.trim_start_matches('0');
        let ordering = a.len().cmp(&b.len()).then_with(|| a.cmp(b));
        if ordering != Ordering::Equal {
            return ordering;
        }
    }
    match (left_pre, right_pre) {
        (None, None) => Ordering::Equal,
        (None, Some(_)) => Ordering::Greater,
        (Some(_), None) => Ordering::Less,
        (Some(a), Some(b)) => {
            let a_parts = a.split('.').collect::<Vec<_>>();
            let b_parts = b.split('.').collect::<Vec<_>>();
            for index in 0..a_parts.len().max(b_parts.len()) {
                match (a_parts.get(index), b_parts.get(index)) {
                    (Some(a), Some(b)) => {
                        let ordering = match (a.parse::<u64>(), b.parse::<u64>()) {
                            (Ok(a), Ok(b)) => a.cmp(&b),
                            _ => match (
                                a.bytes().all(|c| c.is_ascii_digit()),
                                b.bytes().all(|c| c.is_ascii_digit()),
                            ) {
                                (true, false) => Ordering::Less,
                                (false, true) => Ordering::Greater,
                                _ => a.cmp(b),
                            },
                        };
                        if ordering != Ordering::Equal {
                            return ordering;
                        }
                    }
                    (Some(_), None) => return Ordering::Greater,
                    (None, Some(_)) => return Ordering::Less,
                    _ => {}
                }
            }
            Ordering::Equal
        }
    }
}

fn split_version(value: &str) -> (&str, Option<&str>) {
    let without_build = value.split('+').next().unwrap_or(value);
    let mut parts = without_build.splitn(2, '-');
    let core = parts.next().unwrap_or_default();
    let pre = parts.next();
    (core, pre)
}

fn safe_asset_filename(name: &str) -> Result<String> {
    if name.is_empty()
        || name == "."
        || name == ".."
        || name.contains(['/', '\\', '\0', '\r', '\n'])
        || Path::new(name).file_name().and_then(|value| value.to_str()) != Some(name)
    {
        bail!("更新包文件名不安全: {name:?}");
    }
    Ok(name.to_string())
}

fn validate_filename_metadata(filename: &str, version: &str, arch: &str) -> Result<()> {
    let lower = filename.to_ascii_lowercase();
    let expected_suffix = format!("-{arch}.fpk");
    if !lower.ends_with(&expected_suffix) {
        bail!("更新包架构不匹配: {filename}（需要 {arch}）");
    }
    let pattern = Regex::new(r"(?i)^qbittorrent[-_](\d+(?:\.\d+)*)[-_]").unwrap();
    if let Some(captures) = pattern.captures(filename) {
        let file_version = &captures[1];
        if compare_versions(file_version, version) != Ordering::Equal {
            bail!("版本信息不一致: API 返回 {version}, 更新包文件名为 {file_version}");
        }
    }
    Ok(())
}

fn validate_https_url(raw: &str) -> Result<()> {
    let url = Url::parse(raw).context("下载地址无效")?;
    if url.scheme() != "https" || url.host_str().is_none() || !url.username().is_empty() {
        bail!("仅允许不含凭据的 HTTPS 下载地址");
    }
    Ok(())
}

fn parse_sha256_digest(digest: &str) -> Result<String> {
    let digest = digest.trim();
    let hex = digest
        .split_once(':')
        .map(|(algorithm, value)| {
            if algorithm.eq_ignore_ascii_case("sha256") {
                Ok(value)
            } else {
                Err(anyhow!("GitHub 提供了不支持的摘要算法: {algorithm}"))
            }
        })
        .transpose()?
        .unwrap_or(digest);
    normalize_sha256(hex)
}

fn normalize_sha256(value: &str) -> Result<String> {
    let value = value.trim();
    if value.len() != 64 || !value.bytes().all(|byte| byte.is_ascii_hexdigit()) {
        bail!("无效的 SHA-256 摘要");
    }
    Ok(value.to_ascii_lowercase())
}

pub fn sha256_hex(bytes: &[u8]) -> String {
    format!("{:x}", Sha256::digest(bytes))
}

pub fn verify_sha256_file(path: &Path, expected: &str) -> Result<()> {
    let expected = normalize_sha256(expected)?;
    let mut file = File::open(path).context("打开更新包计算 SHA-256 失败")?;
    let mut hasher = Sha256::new();
    let mut buffer = [0_u8; 64 * 1024];
    loop {
        let count = file
            .read(&mut buffer)
            .context("读取更新包计算 SHA-256 失败")?;
        if count == 0 {
            break;
        }
        hasher.update(&buffer[..count]);
    }
    let actual = format!("{:x}", hasher.finalize());
    if actual != expected {
        bail!("SHA-256 校验失败: 期望 {expected}, 实际 {actual}");
    }
    Ok(())
}

async fn fetch_sha256_checksum(client: &Client, url: &str, filename: &str) -> Result<String> {
    validate_https_url(url)?;
    let response = timeout(
        CHECK_TIMEOUT,
        client.get(url).header("User-Agent", USER_AGENT).send(),
    )
    .await
    .context("下载 SHA256SUMS 超时")?
    .context("下载 SHA256SUMS 失败")?;
    let response = ensure_success(response).await?;
    if response
        .content_length()
        .is_some_and(|size| size > MAX_CHECKSUM_SIZE)
    {
        bail!("SHA256SUMS 文件过大");
    }
    let mut stream = response.bytes_stream();
    let mut bytes = Vec::new();
    while let Some(chunk) = stream.next().await {
        let chunk = chunk.context("读取 SHA256SUMS 失败")?;
        if bytes.len() as u64 + chunk.len() as u64 > MAX_CHECKSUM_SIZE {
            bail!("SHA256SUMS 文件过大");
        }
        bytes.extend_from_slice(&chunk);
    }
    let text = String::from_utf8(bytes).context("SHA256SUMS 不是 UTF-8 文本")?;
    let mut fallback = None;
    let mut hash_count = 0_u32;
    for line in text.lines() {
        let mut fields = line.split_whitespace();
        let Some(hash) = fields.next() else { continue };
        let hash = hash.trim_start_matches('\\');
        let Some(name) = fields.next() else { continue };
        let name = name.trim_start_matches('*');
        let normalized = name.rsplit('/').next().unwrap_or(name);
        if normalized.eq_ignore_ascii_case(filename) || name.eq_ignore_ascii_case(filename) {
            return normalize_sha256(hash);
        }
        if hash.len() == 64 {
            hash_count += 1;
            if fallback.is_none() {
                fallback = Some(hash.to_string());
            }
        }
    }
    // A dedicated <asset>.sha256 file commonly contains only the digest.
    if let Some(hash) = fallback.filter(|_| hash_count == 1) {
        return normalize_sha256(&hash);
    }
    bail!("SHA256SUMS 中找不到 {filename} 的摘要")
}

fn prepare_private_update_dir(path: &Path) -> Result<()> {
    fs::create_dir_all(path).context("创建更新目录失败")?;
    let metadata = fs::symlink_metadata(path).context("检查更新目录失败")?;
    if !metadata.is_dir() || metadata.file_type().is_symlink() {
        bail!("更新路径不是普通目录: {}", path.display());
    }
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        fs::set_permissions(path, fs::Permissions::from_mode(0o700))
            .context("设置更新目录私有权限失败")?;
    }
    Ok(())
}

#[allow(clippy::too_many_arguments)]
async fn download_once(
    client: &Client,
    url: &str,
    part_path: &Path,
    expected_size: u64,
    expected_sha256: Option<&str>,
    probe_timeout: Duration,
    label: &str,
    status: &mut UpdateStatus,
    shared_state: &Arc<Mutex<UpdateStatus>>,
) -> Result<u64> {
    let mut options = OpenOptions::new();
    options.write(true).create(true).truncate(true);
    #[cfg(unix)]
    {
        use std::os::unix::fs::OpenOptionsExt;
        options.mode(0o600);
    }
    let mut file =
        tokio::fs::File::from_std(options.open(part_path).context("创建 .part 文件失败")?);
    let response = timeout(
        probe_timeout,
        client.get(url).header("User-Agent", USER_AGENT).send(),
    )
    .await
    .map_err(|_| anyhow!("连接或响应头超时"))?
    .context("网络连接失败")?;
    let response = ensure_success(response).await?;
    let total = response.content_length().unwrap_or(0);
    if total > FPK_MAX_SIZE {
        bail!("文件过大: {total} 字节，上限为 {FPK_MAX_SIZE} 字节");
    }
    if expected_size != 0 && total != 0 && total != expected_size {
        bail!("Content-Length 与 GitHub 不一致: 期望 {expected_size}, 实际 {total}");
    }
    status.total_bytes = total;
    let mut stream = response.bytes_stream();
    let mut downloaded = 0_u64;
    let mut hasher = Sha256::new();
    let started = Instant::now();
    let mut first_chunk = true;
    loop {
        if started.elapsed() > DOWNLOAD_TIMEOUT {
            bail!("下载超时（超过 120 秒）");
        }
        let read_timeout = if first_chunk {
            probe_timeout
        } else {
            IDLE_READ_TIMEOUT
        };
        let chunk = timeout(read_timeout, stream.next())
            .await
            .map_err(|_| anyhow!("首包超时"))?;
        let Some(chunk) = chunk else { break };
        let chunk = chunk.context("下载连接中断")?;
        if chunk.is_empty() {
            continue;
        }
        first_chunk = false;
        downloaded += chunk.len() as u64;
        if downloaded > FPK_MAX_SIZE {
            bail!("下载内容超过 100MB 大小限制");
        }
        if expected_size != 0 && downloaded > expected_size {
            bail!("下载内容超过 GitHub 声明的大小");
        }
        hasher.update(&chunk);
        file.write_all(&chunk)
            .await
            .context("写入 .part 文件失败")?;
        let progress = if total != 0 {
            10 + ((downloaded as f64 / total as f64) * 80.0).min(80.0) as u8
        } else {
            10
        };
        status.progress = progress;
        status.downloaded_bytes = downloaded;
        status.message = if total != 0 {
            format!(
                "{label}：正在下载 {:.1}MB/{:.1}MB",
                downloaded as f64 / 1024.0 / 1024.0,
                total as f64 / 1024.0 / 1024.0
            )
        } else {
            format!(
                "{label}：正在下载 {:.1}MB",
                downloaded as f64 / 1024.0 / 1024.0
            )
        };
        *shared_state
            .lock()
            .unwrap_or_else(|error| error.into_inner()) = status.clone();
    }
    if downloaded == 0 {
        bail!("下载文件为空");
    }
    if expected_size != 0 && downloaded != expected_size {
        bail!("文件大小不匹配: 期望 {expected_size} 字节, 实际 {downloaded} 字节");
    }
    if let Some(expected_sha256) = expected_sha256 {
        let expected = normalize_sha256(expected_sha256)?;
        let actual = format!("{:x}", hasher.finalize());
        if actual != expected {
            bail!("SHA-256 校验失败: 期望 {expected}, 实际 {actual}");
        }
    }
    file.flush().await.context("刷新 .part 文件失败")?;
    file.sync_all().await.context("同步 .part 文件失败")?;
    drop(file);
    Ok(downloaded)
}

#[derive(Debug, Clone)]
pub struct FpkMetadata {
    pub manifest: String,
    pub entries: Vec<String>,
}

fn archive_path(raw: &str) -> Result<PathBuf> {
    if raw.is_empty() || raw.contains(['\0', '\\']) {
        bail!("更新包包含非法路径: {raw:?}");
    }
    let path = Path::new(raw);
    if path.is_absolute()
        || path
            .components()
            .any(|component| !matches!(component, Component::Normal(_)))
    {
        bail!("更新包包含绝对路径或路径穿越: {raw}");
    }
    let bytes = raw.as_bytes();
    if bytes.len() >= 2 && bytes[0].is_ascii_alphabetic() && bytes[1] == b':' {
        bail!("更新包包含 Windows 绝对路径: {raw}");
    }
    Ok(path.to_path_buf())
}

fn required_entry_kind(path: &Path, is_dir: bool) -> Option<&'static str> {
    match path.file_name().and_then(|name| name.to_str())? {
        "manifest" if !is_dir => Some("manifest"),
        "app.tgz" if !is_dir => Some("app.tgz"),
        "cmd" => Some("cmd"),
        _ => None,
    }
}

fn ensure_fpk_entries(entries: &[(String, bool, String)]) -> Result<()> {
    let mut manifest = None;
    let mut app = None;
    let mut cmd = None;
    for (name, is_dir, content) in entries {
        if let Some(kind) = required_entry_kind(Path::new(name), *is_dir) {
            match kind {
                "manifest" if manifest.is_none() => manifest = Some(content.clone()),
                "app.tgz" if app.is_none() => app = Some(()),
                "cmd" if cmd.is_none() => cmd = Some(()),
                _ => bail!("更新包包含重复的必需条目: {name}"),
            }
        }
    }
    if manifest.is_none() {
        bail!("更新包缺少 manifest");
    }
    if app.is_none() {
        bail!("更新包缺少 app.tgz");
    }
    if cmd.is_none() {
        bail!("更新包缺少 cmd");
    }
    Ok(())
}

fn parse_manifest(text: &str) -> Result<(String, String, Option<String>)> {
    let mut appname = None;
    let mut version = None;
    let mut arch = None;
    for line in text.lines() {
        let line = line.trim();
        if line.is_empty() || line.starts_with('#') || line.starts_with('[') {
            continue;
        }
        let Some((key, value)) = line.split_once('=') else {
            continue;
        };
        let value = value.trim();
        match key.trim() {
            "appname" => appname = Some(value.to_string()),
            "version" => version = Some(value.trim_start_matches('v').to_string()),
            "arch" => arch = Some(normalize_arch(value).unwrap_or(value).to_string()),
            _ => {}
        }
    }
    Ok((
        appname.ok_or_else(|| anyhow!("manifest 缺少 appname"))?,
        version.ok_or_else(|| anyhow!("manifest 缺少 version"))?,
        arch,
    ))
}

fn validate_manifest(manifest: &str, appname: &str, version: &str, arch: &str) -> Result<()> {
    let (actual_appname, actual_version, actual_arch) = parse_manifest(manifest)?;
    if actual_appname != appname {
        bail!("manifest appname 不匹配: 期望 {appname}, 实际 {actual_appname}");
    }
    validate_version(&actual_version)?;
    if compare_versions(&actual_version, version) != Ordering::Equal {
        bail!("manifest version 不匹配: 期望 {version}, 实际 {actual_version}");
    }
    let expected_arch = normalize_arch(arch).unwrap_or(arch);
    // fnOS's own manifests normally omit arch (the asset name carries it).
    // If a manifest does declare one, never accept a mismatched architecture.
    if let Some(actual_arch) = actual_arch
        && actual_arch != expected_arch
    {
        bail!("manifest arch 不匹配: 期望 {expected_arch}, 实际 {actual_arch}");
    }
    Ok(())
}

/// Validate a tar.gz or ZIP FPK without extracting it to the filesystem.
/// All entries are checked for traversal and links before the manifest is used.
pub fn validate_fpk(path: &Path) -> Result<FpkMetadata> {
    let size = fs::metadata(path).context("读取 FPK 文件失败")?.len();
    if size == 0 || size > FPK_MAX_SIZE {
        bail!("FPK 大小非法: {size} 字节");
    }
    let mut bytes = Vec::with_capacity(size as usize);
    File::open(path)
        .context("打开 FPK 文件失败")?
        .take(FPK_MAX_SIZE + 1)
        .read_to_end(&mut bytes)
        .context("读取 FPK 文件失败")?;
    if bytes.len() as u64 > FPK_MAX_SIZE {
        bail!("FPK 超过 100MB 大小限制");
    }
    if bytes.starts_with(&[0x1f, 0x8b]) {
        validate_fpk_tar(&bytes)
    } else if bytes.starts_with(b"PK\x03\x04") || bytes.starts_with(b"PK\x05\x06") {
        validate_fpk_zip(&bytes)
    } else {
        bail!("FPK 魔数无效: 需要 tar.gz 或 ZIP 更新包");
    }
}

fn validate_fpk_tar(bytes: &[u8]) -> Result<FpkMetadata> {
    let decoder = flate2::read::GzDecoder::new(bytes);
    let mut archive = Archive::new(decoder);
    let mut entries = Vec::new();
    let mut manifest = None;
    let mut count = 0_usize;
    for entry in archive.entries().context("解析 FPK tar 失败")? {
        count += 1;
        if count > 100_000 {
            bail!("FPK 条目过多");
        }
        let mut entry = entry.context("读取 FPK tar 条目失败")?;
        let entry_type = entry.header().entry_type();
        if entry_type.is_symlink() || entry_type.is_hard_link() {
            bail!("FPK 不允许符号链接或硬链接: {}", entry.path()?.display());
        }
        if !entry_type.is_file() && !entry_type.is_dir() {
            bail!("FPK 包含不支持的条目类型: {}", entry.path()?.display());
        }
        let raw = entry
            .path()
            .context("读取 FPK tar 路径失败")?
            .to_string_lossy()
            .into_owned();
        let path = archive_path(&raw)?;
        let is_dir = entry_type.is_dir();
        let is_manifest = required_entry_kind(&path, is_dir) == Some("manifest");
        if is_manifest {
            if entry.size() > MAX_MANIFEST_SIZE as u64 {
                bail!("FPK manifest 过大");
            }
            let mut content = String::new();
            entry
                .read_to_string(&mut content)
                .context("读取 FPK manifest 失败")?;
            manifest = Some(content);
        } else {
            let mut limited = entry.take(MAX_ARCHIVE_MEMBER_SIZE + 1);
            let copied =
                io::copy(&mut limited, &mut io::sink()).context("校验 FPK tar 条目失败")?;
            if copied > MAX_ARCHIVE_MEMBER_SIZE {
                bail!("FPK 解压后条目过大");
            }
        }
        entries.push((path.to_string_lossy().into_owned(), is_dir, String::new()));
    }
    let manifest = manifest.ok_or_else(|| anyhow!("更新包缺少 manifest"))?;
    ensure_fpk_entries(&entries)?;
    Ok(FpkMetadata {
        manifest,
        entries: entries.into_iter().map(|(name, _, _)| name).collect(),
    })
}

#[derive(Debug)]
struct ZipEntry<'a> {
    name: String,
    method: u16,
    is_dir: bool,
    data: &'a [u8],
    uncompressed_size: u64,
}

fn zip_u16(bytes: &[u8], offset: usize) -> Result<u16> {
    let end = offset
        .checked_add(2)
        .ok_or_else(|| anyhow!("ZIP 偏移溢出"))?;
    let slice = bytes
        .get(offset..end)
        .ok_or_else(|| anyhow!("ZIP 文件截断"))?;
    Ok(u16::from_le_bytes([slice[0], slice[1]]))
}

fn zip_u32(bytes: &[u8], offset: usize) -> Result<u32> {
    let end = offset
        .checked_add(4)
        .ok_or_else(|| anyhow!("ZIP 偏移溢出"))?;
    let slice = bytes
        .get(offset..end)
        .ok_or_else(|| anyhow!("ZIP 文件截断"))?;
    Ok(u32::from_le_bytes([slice[0], slice[1], slice[2], slice[3]]))
}

fn validate_fpk_zip(bytes: &[u8]) -> Result<FpkMetadata> {
    let eocd_offset = (0..=bytes.len().saturating_sub(22))
        .rev()
        .find(|&offset| {
            bytes.get(offset..offset + 4) == Some(b"PK\x05\x06")
                && offset + 22 + zip_u16(bytes, offset + 20).unwrap_or(0) as usize == bytes.len()
        })
        .ok_or_else(|| anyhow!("ZIP 缺少有效的结束记录"))?;
    let entries = zip_u16(bytes, eocd_offset + 10)? as usize;
    let central_size = zip_u32(bytes, eocd_offset + 12)? as usize;
    let central_offset = zip_u32(bytes, eocd_offset + 16)? as usize;
    if zip_u16(bytes, eocd_offset + 4)? != 0
        || zip_u16(bytes, eocd_offset + 6)? != 0
        || zip_u16(bytes, eocd_offset + 8)? != entries as u16
    {
        bail!("不支持多磁盘或跨段 ZIP");
    }
    if central_offset.checked_add(central_size) != Some(eocd_offset) {
        bail!("ZIP 中央目录长度或偏移无效");
    }
    if entries > 100_000 {
        bail!("FPK 条目过多");
    }
    let mut parsed = Vec::with_capacity(entries);
    let mut cursor = central_offset;
    for _ in 0..entries {
        if bytes.get(cursor..cursor + 4) != Some(b"PK\x01\x02") {
            bail!("ZIP 中央目录条目无效");
        }
        let flags = zip_u16(bytes, cursor + 8)?;
        let method = zip_u16(bytes, cursor + 10)?;
        let crc = zip_u32(bytes, cursor + 16)?;
        let compressed_size = zip_u32(bytes, cursor + 20)? as u64;
        let uncompressed_size = zip_u32(bytes, cursor + 24)? as u64;
        let name_len = zip_u16(bytes, cursor + 28)? as usize;
        let extra_len = zip_u16(bytes, cursor + 30)? as usize;
        let comment_len = zip_u16(bytes, cursor + 32)? as usize;
        let external_attrs = zip_u32(bytes, cursor + 38)?;
        let local_offset = zip_u32(bytes, cursor + 42)? as u64;
        let name_start = cursor + 46;
        let data_start = name_start + name_len + extra_len + comment_len;
        if data_start > central_offset + central_size {
            bail!(
                "ZIP 中央目录条目越界: cursor={cursor}, data_start={data_start}, central_offset={central_offset}, name_len={name_len}, extra_len={extra_len}, comment_len={comment_len}"
            );
        }
        let name_bytes = bytes
            .get(name_start..name_start + name_len)
            .ok_or_else(|| anyhow!("ZIP 文件名截断"))?;
        let name = String::from_utf8(name_bytes.to_vec()).context("ZIP 文件名不是 UTF-8")?;
        let _path = archive_path(&name)?;
        let is_dir = name.ends_with('/') || external_attrs & 0x10 != 0;
        let unix_mode = external_attrs >> 16;
        if unix_mode & 0o170000 == 0o120000 {
            bail!("FPK 不允许符号链接: {name}");
        }
        if flags & 1 != 0 {
            bail!("FPK 不允许加密的 ZIP 条目: {name}");
        }
        if !matches!(method, 0 | 8) {
            bail!("不支持的 ZIP 压缩方法 {method}: {name}");
        }
        if uncompressed_size > MAX_ARCHIVE_MEMBER_SIZE && !is_dir {
            bail!("FPK 解压后条目过大: {name}");
        }
        let local = local_offset as usize;
        if bytes.get(local..local + 30).is_none()
            || bytes.get(local..local + 4) != Some(b"PK\x03\x04")
        {
            bail!("ZIP 本地文件头无效: {name}");
        }
        let local_name_len = zip_u16(bytes, local + 26)? as usize;
        let local_extra_len = zip_u16(bytes, local + 28)? as usize;
        let member_start = local + 30 + local_name_len + local_extra_len;
        let member_end = member_start + compressed_size as usize;
        if member_end > central_offset {
            bail!("ZIP 条目数据越界: {name}");
        }
        let data = bytes
            .get(member_start..member_end)
            .ok_or_else(|| anyhow!("ZIP 条目数据截断"))?;
        let actual_crc = zip_entry_crc(data, method, uncompressed_size, &name)?;
        if actual_crc != crc {
            bail!("ZIP CRC 校验失败: {name}");
        }
        parsed.push(ZipEntry {
            name,
            method,
            is_dir,
            data,
            uncompressed_size,
        });
        cursor = data_start;
    }
    if cursor != central_offset + central_size {
        bail!("ZIP 中央目录存在未解析数据");
    }
    let mut metadata_entries = Vec::new();
    let mut manifest = None;
    for entry in &parsed {
        let required = required_entry_kind(Path::new(&entry.name), entry.is_dir);
        if required == Some("manifest") {
            if entry.uncompressed_size > MAX_MANIFEST_SIZE as u64 {
                bail!("FPK manifest 过大");
            }
            let data = zip_entry_data(entry)?;
            manifest = Some(String::from_utf8(data).context("FPK manifest 不是 UTF-8")?);
        }
        metadata_entries.push((entry.name.clone(), entry.is_dir, String::new()));
    }
    let manifest = manifest.ok_or_else(|| anyhow!("更新包缺少 manifest"))?;
    ensure_fpk_entries(&metadata_entries)?;
    Ok(FpkMetadata {
        manifest,
        entries: metadata_entries
            .into_iter()
            .map(|(name, _, _)| name)
            .collect(),
    })
}

fn zip_entry_crc(data: &[u8], method: u16, expected_size: u64, name: &str) -> Result<u32> {
    let mut crc = Crc32::new();
    let mut count = 0_u64;
    let mut buffer = [0_u8; 64 * 1024];
    match method {
        0 => {
            crc.update(data);
            count = data.len() as u64;
        }
        8 => {
            let mut decoder = DeflateDecoder::new(data);
            loop {
                let read = decoder.read(&mut buffer).context("解压 ZIP 条目失败")?;
                if read == 0 {
                    break;
                }
                count += read as u64;
                if count > MAX_ARCHIVE_MEMBER_SIZE || count > expected_size {
                    bail!("ZIP 条目解压后过大: {name}");
                }
                crc.update(&buffer[..read]);
            }
        }
        _ => bail!("不支持的 ZIP 压缩方法: {method}"),
    }
    if count != expected_size {
        bail!("ZIP 条目大小不匹配: {name}");
    }
    Ok(crc.finish())
}

fn zip_entry_data(entry: &ZipEntry<'_>) -> Result<Vec<u8>> {
    let mut data = Vec::with_capacity(entry.uncompressed_size as usize);
    if entry.method == 0 {
        data.extend_from_slice(entry.data);
    } else {
        DeflateDecoder::new(entry.data)
            .read_to_end(&mut data)
            .context("读取 ZIP manifest 失败")?;
    }
    Ok(data)
}

struct Crc32(u32);

impl Crc32 {
    fn new() -> Self {
        Self(u32::MAX)
    }

    fn update(&mut self, bytes: &[u8]) {
        static TABLE: std::sync::OnceLock<[u32; 256]> = std::sync::OnceLock::new();
        let table = TABLE.get_or_init(|| {
            let mut table = [0_u32; 256];
            for (index, value) in table.iter_mut().enumerate() {
                let mut crc = index as u32;
                for _ in 0..8 {
                    crc = if crc & 1 != 0 {
                        (crc >> 1) ^ 0xedb8_8320
                    } else {
                        crc >> 1
                    };
                }
                *value = crc;
            }
            table
        });
        for &byte in bytes {
            self.0 = (self.0 >> 8) ^ table[((self.0 as u8) ^ byte) as usize];
        }
    }

    fn finish(self) -> u32 {
        !self.0
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use flate2::{Compression, write::GzEncoder};
    use std::io::Write;
    use tar::Builder;

    struct TempDir(PathBuf);

    impl TempDir {
        fn new() -> std::io::Result<Self> {
            use std::sync::atomic::{AtomicU64, Ordering};
            static NEXT: AtomicU64 = AtomicU64::new(0);
            let path = std::env::temp_dir().join(format!(
                "qbittorrent-update-test-{}-{}",
                std::process::id(),
                NEXT.fetch_add(1, Ordering::Relaxed)
            ));
            fs::create_dir(&path)?;
            Ok(Self(path))
        }

        fn path(&self) -> &Path {
            &self.0
        }
    }

    impl Drop for TempDir {
        fn drop(&mut self) {
            let _ = fs::remove_dir_all(&self.0);
        }
    }

    fn manifest(version: &str, appname: &str, arch: Option<&str>) -> String {
        format!(
            "appname = {appname}\nversion = {version}\nplatform = all\n{}\n",
            arch.map(|arch| format!("arch = {arch}\n"))
                .unwrap_or_default()
        )
    }

    fn make_tar(entries: Vec<(&str, &str, tar::EntryType)>) -> Vec<u8> {
        let mut tar = Builder::new(Vec::new());
        for (name, content, kind) in entries {
            let mut header = tar::Header::new_gnu();
            header.set_size(content.len() as u64);
            header.set_mode(0o644);
            header.set_entry_type(kind);
            if name.len() <= 100 {
                // Deliberately bypass tar's safe-path setter so tests can build
                // hostile archives for the validator to reject.
                let raw = header.as_mut_bytes();
                raw[..name.len()].copy_from_slice(name.as_bytes());
            } else {
                header.set_path(name).unwrap();
            }
            header.set_cksum();
            tar.append(&header, content.as_bytes()).unwrap();
        }
        let tar = tar.into_inner().unwrap();
        let mut gzip = GzEncoder::new(Vec::new(), Compression::default());
        gzip.write_all(&tar).unwrap();
        gzip.finish().unwrap()
    }

    fn valid_tar() -> Vec<u8> {
        make_tar(vec![
            (
                "manifest",
                &manifest("1.2.3", APP_NAME, None),
                tar::EntryType::Regular,
            ),
            ("app.tgz", "application", tar::EntryType::Regular),
            ("cmd", "", tar::EntryType::Directory),
        ])
    }

    #[test]
    fn version_comparison_is_numeric_and_handles_prefixes() {
        assert_eq!(compare_versions("1.9.0", "1.10.0"), Ordering::Less);
        assert_eq!(compare_versions("v1.2.3", "1.2.3.0"), Ordering::Equal);
        assert_eq!(compare_versions("2.0", "10.0"), Ordering::Less);
        assert_eq!(compare_versions("1.0.0", "1.0.0-rc.1"), Ordering::Greater);
        assert_eq!(
            compare_versions("1.0.0-rc.2", "1.0.0-rc.10"),
            Ordering::Less
        );
        assert_eq!(compare_versions("1.0.0-rc.1", "1.0.0"), Ordering::Less);
        assert_eq!(
            compare_versions("1.0.0+build1", "1.0.0+build2"),
            Ordering::Equal
        );
        assert_eq!(compare_versions("bad", "worse"), Ordering::Less);
    }

    #[test]
    fn downgrade_is_never_offered_as_an_update() {
        assert!(!has_update("5.3.1.1", "5.3.1.0"));
        assert!(has_update("5.3.1.0", "5.3.1.1"));
        assert!(!has_update("5.3.1", "5.3.1.0"));
        assert!(!has_update("5.3.1.0", "5.3.1"));
    }

    #[test]
    fn architecture_aliases_are_normalized() {
        assert_eq!(normalize_arch("aarch64"), Some("arm64"));
        assert_eq!(normalize_arch("x86_64"), Some("amd64"));
        assert_eq!(normalize_arch("riscv64"), None);
        assert!(
            validate_filename_metadata("qbittorrent-1.2.3-amd64.fpk", "1.2.3", "amd64").is_ok()
        );
        assert!(
            validate_filename_metadata("qbittorrent-1.2.3-arm64.fpk", "1.2.3", "amd64").is_err()
        );
        assert!(
            validate_filename_metadata("qbittorrent-1.2.2-amd64.fpk", "1.2.3", "amd64").is_err()
        );
    }

    #[test]
    fn tar_fpk_requires_all_entries_and_matching_manifest() {
        let dir = TempDir::new().unwrap();
        let path = dir.path().join("valid.fpk");
        fs::write(&path, valid_tar()).unwrap();
        let metadata = validate_fpk(&path).unwrap();
        validate_manifest(&metadata.manifest, APP_NAME, "1.2.3", "arm64").unwrap();
        assert!(validate_manifest(&metadata.manifest, "other", "1.2.3", "arm64").is_err());
        assert!(validate_manifest(&metadata.manifest, APP_NAME, "1.2.4", "arm64").is_err());
        assert!(
            validate_manifest(
                &manifest("1.2.3", APP_NAME, Some("amd64")),
                APP_NAME,
                "1.2.3",
                "arm64"
            )
            .is_err()
        );

        let missing_cmd = make_tar(vec![
            (
                "manifest",
                &manifest("1.2.3", APP_NAME, None),
                tar::EntryType::Regular,
            ),
            ("app.tgz", "application", tar::EntryType::Regular),
        ]);
        fs::write(&path, missing_cmd).unwrap();
        assert!(validate_fpk(&path).unwrap_err().to_string().contains("cmd"));
    }

    #[test]
    fn tar_fpk_rejects_traversal_absolute_paths_and_links() {
        let dir = TempDir::new().unwrap();
        let path = dir.path().join("bad.fpk");
        for bad_name in ["../manifest", "/manifest", "cmd/../../escape"] {
            fs::write(
                &path,
                make_tar(vec![
                    (bad_name, "bad", tar::EntryType::Regular),
                    ("app.tgz", "application", tar::EntryType::Regular),
                    ("cmd", "", tar::EntryType::Directory),
                ]),
            )
            .unwrap();
            let error = validate_fpk(&path).unwrap_err().to_string();
            assert!(
                error.contains("路径") || error.contains("manifest"),
                "{error}"
            );
        }
        fs::write(
            &path,
            make_tar(vec![
                (
                    "manifest",
                    &manifest("1.2.3", APP_NAME, None),
                    tar::EntryType::Regular,
                ),
                ("app.tgz", "application", tar::EntryType::Regular),
                ("cmd", "", tar::EntryType::Directory),
                ("link", "manifest", tar::EntryType::symlink()),
            ]),
        )
        .unwrap();
        assert!(
            validate_fpk(&path)
                .unwrap_err()
                .to_string()
                .contains("符号链接")
        );
    }

    #[test]
    fn sha256_known_vector_and_file_verification() {
        assert_eq!(
            sha256_hex(b"abc"),
            "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
        );
        assert_eq!(normalize_sha256(&"AB".repeat(32)).unwrap(), "ab".repeat(32));
        assert!(normalize_sha256("not-a-digest").is_err());
        let dir = TempDir::new().unwrap();
        let path = dir.path().join("test.fpk");
        fs::write(&path, b"abc").unwrap();
        verify_sha256_file(&path, &sha256_hex(b"abc")).unwrap();
        assert!(verify_sha256_file(&path, &"00".repeat(32)).is_err());
    }

    #[test]
    fn manifest_rejects_missing_identity_and_invalid_version() {
        assert!(parse_manifest("platform = all\n").is_err());
        assert!(
            validate_manifest(
                "appname = qbittorrent\nversion = nope\n",
                APP_NAME,
                "1.0",
                "amd64"
            )
            .is_err()
        );
    }

    // Minimal ZIP writer used to exercise the dependency-free ZIP validator.
    fn make_zip(files: Vec<(&str, &[u8])>, symlink: Option<&str>) -> Vec<u8> {
        use crc::Crc;
        let file_count = files.len() as u16;
        let mut out = Vec::new();
        let mut central = Vec::new();
        for (name, data) in files {
            let offset = out.len() as u32;
            let checksum = {
                let mut crc = Crc::new();
                crc.update(data);
                crc.finish()
            };
            let name_bytes = name.as_bytes();
            out.extend_from_slice(b"PK\x03\x04");
            out.extend_from_slice(&20_u16.to_le_bytes());
            out.extend_from_slice(&0_u16.to_le_bytes());
            out.extend_from_slice(&0_u16.to_le_bytes());
            out.extend_from_slice(&0_u16.to_le_bytes());
            out.extend_from_slice(&0_u16.to_le_bytes());
            out.extend_from_slice(&checksum.to_le_bytes());
            out.extend_from_slice(&(data.len() as u32).to_le_bytes());
            out.extend_from_slice(&(data.len() as u32).to_le_bytes());
            out.extend_from_slice(&(name_bytes.len() as u16).to_le_bytes());
            out.extend_from_slice(&0_u16.to_le_bytes());
            out.extend_from_slice(name_bytes);
            out.extend_from_slice(data);
            let mode = if symlink == Some(name) {
                0o120777_u32
            } else {
                0o100644_u32
            };
            central.extend_from_slice(b"PK\x01\x02");
            central.extend_from_slice(&20_u16.to_le_bytes());
            central.extend_from_slice(&20_u16.to_le_bytes());
            central.extend_from_slice(&0_u16.to_le_bytes());
            central.extend_from_slice(&0_u16.to_le_bytes());
            central.extend_from_slice(&0_u16.to_le_bytes());
            central.extend_from_slice(&0_u16.to_le_bytes());
            central.extend_from_slice(&checksum.to_le_bytes());
            central.extend_from_slice(&(data.len() as u32).to_le_bytes());
            central.extend_from_slice(&(data.len() as u32).to_le_bytes());
            central.extend_from_slice(&(name_bytes.len() as u16).to_le_bytes());
            central.extend_from_slice(&0_u16.to_le_bytes());
            central.extend_from_slice(&0_u16.to_le_bytes());
            central.extend_from_slice(&0_u16.to_le_bytes());
            central.extend_from_slice(&0_u16.to_le_bytes());
            central.extend_from_slice(
                &((mode << 16) | if name.ends_with('/') { 0x10 } else { 0 }).to_le_bytes(),
            );
            central.extend_from_slice(&offset.to_le_bytes());
            central.extend_from_slice(name_bytes);
        }
        let central_offset = out.len() as u32;
        out.extend_from_slice(&central);
        out.extend_from_slice(b"PK\x05\x06");
        out.extend_from_slice(&0_u16.to_le_bytes());
        out.extend_from_slice(&0_u16.to_le_bytes());
        out.extend_from_slice(&file_count.to_le_bytes());
        out.extend_from_slice(&file_count.to_le_bytes());
        out.extend_from_slice(&(central.len() as u32).to_le_bytes());
        out.extend_from_slice(&central_offset.to_le_bytes());
        out.extend_from_slice(&0_u16.to_le_bytes());
        out
    }

    mod crc {
        pub struct Crc(pub u32);
        impl Crc {
            pub fn new() -> Self {
                Self(u32::MAX)
            }
            pub fn update(&mut self, bytes: &[u8]) {
                for &byte in bytes {
                    self.0 ^= byte as u32;
                    for _ in 0..8 {
                        self.0 = (self.0 >> 1) ^ (0xedb8_8320 & (0_u32.wrapping_sub(self.0 & 1)));
                    }
                }
            }
            pub fn finish(self) -> u32 {
                !self.0
            }
        }
    }

    #[test]
    fn zip_fpk_is_checked_and_rejects_unsafe_entries() {
        let dir = TempDir::new().unwrap();
        let path = dir.path().join("valid.zip.fpk");
        fs::write(
            &path,
            make_zip(
                vec![
                    ("manifest", manifest("1.2.3", APP_NAME, None).as_bytes()),
                    ("app.tgz", b"application"),
                    ("cmd/", b""),
                ],
                None,
            ),
        )
        .unwrap();
        let metadata = validate_fpk(&path).unwrap();
        validate_manifest(&metadata.manifest, APP_NAME, "1.2.3", "arm64").unwrap();
        fs::write(
            &path,
            make_zip(
                vec![
                    ("../manifest", manifest("1.2.3", APP_NAME, None).as_bytes()),
                    ("app.tgz", b"application"),
                    ("cmd/", b""),
                ],
                None,
            ),
        )
        .unwrap();
        assert!(validate_fpk(&path).is_err());
        fs::write(
            &path,
            make_zip(
                vec![
                    ("manifest", manifest("1.2.3", APP_NAME, None).as_bytes()),
                    ("app.tgz", b"application"),
                    ("cmd/", b""),
                ],
                Some("manifest"),
            ),
        )
        .unwrap();
        assert!(
            validate_fpk(&path)
                .unwrap_err()
                .to_string()
                .contains("符号链接")
        );
    }
}
