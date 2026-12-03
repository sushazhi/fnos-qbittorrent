use std::time::Duration;

use anyhow::{Context, Result};
use reqwest::{Client, Method, Response};
use serde_json::Value;

#[derive(Clone)]
pub struct QbtClient {
    client: Client,
    base_url: String,
}

impl QbtClient {
    pub fn new(port: u16) -> Self {
        Self {
            client: Client::builder()
                .no_proxy()
                .timeout(Duration::from_secs(15))
                .build()
                .expect("reqwest client"),
            base_url: format!("http://127.0.0.1:{port}"),
        }
    }

    pub async fn request(
        &self,
        method: Method,
        path: &str,
        form: Option<&[(&str, &str)]>,
        json_body: Option<&Value>,
    ) -> Result<Response> {
        let mut request = self
            .client
            .request(method, format!("{}{}", self.base_url, path));
        if let Some(form) = form {
            request = request.form(form);
        }
        if let Some(json_body) = json_body {
            request = request.json(json_body);
        }
        request
            .send()
            .await
            .context("qBittorrent Web API request failed")
    }

    pub async fn get(&self, path: &str) -> Result<Response> {
        self.request(Method::GET, path, None, None).await
    }

    pub async fn post_form(&self, path: &str, form: &[(&str, &str)]) -> Result<Response> {
        self.request(Method::POST, path, Some(form), None).await
    }

    pub async fn post_json(&self, path: &str, body: &Value) -> Result<Response> {
        self.request(Method::POST, path, None, Some(body)).await
    }
}
