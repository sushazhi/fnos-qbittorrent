use std::io::Read;

use anyhow::{Context, Result};
use bytes::Bytes;
use flate2::read::{DeflateDecoder, GzDecoder};
use regex::Regex;

pub fn decompress_body(body: &[u8], encoding: &str) -> Option<Vec<u8>> {
    match encoding.to_ascii_lowercase().as_str() {
        "" => Some(body.to_vec()),
        "gzip" | "x-gzip" => {
            let mut decoder = GzDecoder::new(body);
            let mut out = Vec::new();
            decoder.read_to_end(&mut out).ok()?;
            Some(out)
        }
        "deflate" => {
            let mut decoder = DeflateDecoder::new(body);
            let mut out = Vec::new();
            decoder.read_to_end(&mut out).ok()?;
            Some(out)
        }
        _ => None,
    }
}

pub fn rewrite_and_inject(
    body: &[u8],
    content_encoding: &str,
    prefix: &str,
    head_scripts: &str,
    body_scripts: &str,
) -> Result<Bytes> {
    let decoded = decompress_body(body, content_encoding)
        .context("unsupported or invalid content encoding for HTML response")?;
    let html = String::from_utf8_lossy(&decoded).into_owned();
    let root_attr = Regex::new(r#"(?i)(src|href|action)=(['"])/"#).expect("valid regex");
    let rewritten = root_attr.replace_all(&html, |captures: &regex::Captures<'_>| {
        let matched = captures.get(0).expect("regex match");
        let rest = &html[matched.end()..];
        if rest.starts_with("app/")
            || rest.starts_with("cgi/")
            || rest.starts_with("/app/")
            || rest.starts_with("/cgi/")
        {
            return matched.as_str().to_string();
        }
        format!("{}={}{}/", &captures[1], &captures[2], prefix)
    });
    let mut html = rewritten.into_owned();

    if let Some(index) = html.find("</head>") {
        html.insert_str(index, head_scripts);
    } else {
        html.push_str(head_scripts);
    }

    if let Some(index) = html.find("</body>") {
        html.insert_str(index, body_scripts);
    } else {
        html.push_str(body_scripts);
    }

    Ok(Bytes::from(html.into_bytes()))
}

pub fn content_security_policy() -> &'static str {
    "default-src 'self' 'unsafe-inline' 'unsafe-eval' data: blob:; frame-ancestors *; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline';"
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rewrites_root_paths_and_injects() {
        let input = b"<html><head></head><body><img src=\"/img/a.png\"><a href=\"/app/x\">x</a></body></html>";
        let out = rewrite_and_inject(
            input,
            "",
            "/app/qbittorrent",
            "<script>h</script>",
            "<script>b</script>",
        )
        .unwrap();
        let text = String::from_utf8(out.to_vec()).unwrap();
        assert!(text.contains("src=\"/app/qbittorrent/img/a.png\""));
        assert!(text.contains("href=\"/app/x\""));
        assert!(text.contains("<script>h</script></head>"));
        assert!(text.contains("<script>b</script></body>"));
    }

    #[test]
    fn rejects_unknown_encoding() {
        assert!(decompress_body(b"data", "br").is_none());
    }
}
