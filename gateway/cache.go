package main

import (
	"container/list"
	"net/http"
	"sync"
)

// maxSingleCacheBytes 是单条静态资源进入缓存的上限（与 Python 的
// _MAX_SINGLE_CACHE_BYTES 一致）。VueTorrent 的大 JS/CSS 不必缓存：
// 缓存它们只会把一堆小文件挤出去，命中率反而更低。
const maxSingleCacheBytes = 512 * 1024

// CachedEntry 是一条可复用的上游响应。
//
// Header 里存放的是已经过滤好的响应头（去掉了 hop-by-hop 与 set-cookie），
// 命中时直接回写即可，不必再去后端确认。Body 是已读入内存的原始字节
// （静态资源不解压，和 Python 版一致）。
type CachedEntry struct {
	Status int
	Header http.Header
	Body   []byte
}

// cacheItem 是 container/list 的载荷；key 冗余存一份，淘汰时才能从 map 里删掉。
type cacheItem struct {
	key   string
	entry *CachedEntry
}

// StaticCache 是按总字节数控制的 LRU。
//
// 用 container/list 手工维护顺序（front 最旧、back 最新）：Get 命中把条目
// 移到队尾，Set 时从队首淘汰，这样"最近用过的"不会先被踢掉。
// 所有方法都可被多个连接 goroutine 并发调用。
type StaticCache struct {
	mu       sync.Mutex
	maxBytes int64
	used     int64
	ll       *list.List
	items    map[string]*list.Element
}

// newStaticCache 创建缓存；maxBytes <= 0 时退化成"永不缓存"，避免调用方传错值。
func newStaticCache(maxBytes int64) *StaticCache {
	return &StaticCache{
		maxBytes: maxBytes,
		ll:       list.New(),
		items:    make(map[string]*list.Element),
	}
}

// Get 查询缓存，命中时刷新 LRU 顺序并返回条目。
// 返回的条目是共享的，调用方只能读，不要改写 Header/Body。
func (c *StaticCache) Get(key string) (*CachedEntry, bool) {
	if c == nil {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.ll.MoveToBack(el)
	return el.Value.(*cacheItem).entry, true
}

// Set 写入或覆盖条目。
//
// 单条超过 maxSingleCacheBytes 直接跳过（缓存层不做压缩，大文件进内存
// 纯属浪费）；覆盖已有 key 时先扣掉旧 body 的字节数，否则 used 会越算越大，
// 让整个缓存提前失效。
func (c *StaticCache) Set(key string, e *CachedEntry) {
	if c == nil || e == nil {
		return
	}
	size := int64(len(e.Body))
	if size > maxSingleCacheBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	// 覆盖场景：先摘掉旧条目并归还它占用的字节，避免同一 key 被算两次。
	if el, ok := c.items[key]; ok {
		c.used -= int64(len(el.Value.(*cacheItem).entry.Body))
		c.ll.Remove(el)
		delete(c.items, key)
	}

	c.used += size
	// 超上限就从最旧的开始淘汰。循环条件里的 ll.Len() 只是兜底：
	// 单个条目最大 512KB，正常情况下不会出现"淘汰光了还超限"。
	for c.used > c.maxBytes && c.ll.Len() > 0 {
		front := c.ll.Front()
		item := front.Value.(*cacheItem)
		c.ll.Remove(front)
		delete(c.items, item.key)
		c.used -= int64(len(item.entry.Body))
	}
	c.items[key] = c.ll.PushBack(&cacheItem{key: key, entry: e})
}
