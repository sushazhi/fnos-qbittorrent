use std::collections::{HashMap, VecDeque};

use bytes::Bytes;
use tokio::sync::Mutex;

const MAX_SINGLE_BYTES: usize = 512 * 1024;
const MAX_TOTAL_BYTES: usize = 16 * 1024 * 1024;

#[derive(Clone)]
pub struct CachedResponse {
    pub status: u16,
    pub headers: Vec<(String, String)>,
    pub body: Bytes,
}

struct Entry {
    key: String,
    response: CachedResponse,
    bytes: usize,
}

#[derive(Default)]
pub struct ResponseCache {
    entries: HashMap<String, Entry>,
    order: VecDeque<String>,
    used_bytes: usize,
    max_total_bytes: usize,
}

impl ResponseCache {
    pub fn new() -> Self {
        Self {
            entries: HashMap::new(),
            order: VecDeque::new(),
            used_bytes: 0,
            max_total_bytes: MAX_TOTAL_BYTES,
        }
    }

    fn touch(&mut self, key: &str) {
        if let Some(pos) = self.order.iter().position(|item| item == key) {
            self.order.remove(pos);
        }
        self.order.push_back(key.to_string());
    }

    fn remove(&mut self, key: &str) {
        if let Some(entry) = self.entries.remove(key) {
            self.used_bytes = self.used_bytes.saturating_sub(entry.bytes);
        }
        if let Some(pos) = self.order.iter().position(|item| item == key) {
            self.order.remove(pos);
        }
    }

    fn evict_oldest(&mut self) {
        while self.used_bytes > self.max_total_bytes {
            let Some(key) = self.order.pop_front() else {
                break;
            };
            self.remove(&key);
        }
    }

    pub fn get(&mut self, key: &str) -> Option<CachedResponse> {
        let response = self.entries.get(key)?.response.clone();
        self.touch(key);
        Some(response)
    }

    pub fn put(&mut self, key: String, response: CachedResponse) {
        if response.body.is_empty() || response.body.len() > MAX_SINGLE_BYTES {
            return;
        }
        self.remove(&key);
        let bytes = response.body.len();
        self.used_bytes += bytes;
        self.entries.insert(
            key.clone(),
            Entry {
                key: key.clone(),
                response,
                bytes,
            },
        );
        self.order.push_back(key);
        self.evict_oldest();
    }

    pub fn clear(&mut self) {
        self.entries.clear();
        self.order.clear();
        self.used_bytes = 0;
    }
}

pub type SharedResponseCache = Mutex<ResponseCache>;

#[cfg(test)]
mod tests {
    use super::*;

    fn response(body: &'static [u8]) -> CachedResponse {
        CachedResponse {
            status: 200,
            headers: vec![],
            body: Bytes::from_static(body),
        }
    }

    #[test]
    fn lru_evicts_oldest() {
        let mut cache = ResponseCache::new();
        cache.max_total_bytes = 8;
        cache.put("a".into(), response(b"aaaa"));
        cache.put("b".into(), response(b"bbbb"));
        assert!(cache.get("a").is_some());
        cache.put("c".into(), response(b"cccc"));
        assert!(cache.get("b").is_none());
        assert!(cache.get("a").is_some());
        assert!(cache.get("c").is_some());
    }

    #[test]
    fn skips_large_entries() {
        let mut cache = ResponseCache::new();
        let large = vec![0u8; MAX_SINGLE_BYTES + 1];
        cache.put(
            "large".into(),
            CachedResponse {
                status: 200,
                headers: vec![],
                body: Bytes::from(large),
            },
        );
        assert!(cache.get("large").is_none());
    }
}
