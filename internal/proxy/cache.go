package proxy

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

// responseCache 非流式响应的内存缓存。
//
// 只缓存确定性请求：流式响应无法缓存（客户端期待增量到达），带随机性的
// 采样参数也不缓存。默认 TTL=0 即关闭，需要显式配置才生效。
type responseCache struct {
	mu    sync.Mutex
	items map[string]cacheItem
	ttl   time.Duration
	max   int

	hits   int64
	misses int64
	evicts int64
}

type cacheItem struct {
	body []byte
	at   time.Time
}

// NewCache 构造响应缓存。ttl <= 0 时返回的实例不缓存任何东西。
func NewCache(ttl time.Duration, max int) *responseCache { return newResponseCache(ttl, max) }

func newResponseCache(ttl time.Duration, max int) *responseCache {
	if max <= 0 {
		max = 500
	}
	return &responseCache{items: map[string]cacheItem{}, ttl: ttl, max: max}
}

// Enabled 缓存是否生效。ttl <= 0 视为关闭。
func (c *responseCache) Enabled() bool { return c != nil && c.ttl > 0 }

// cacheKey 由模型名与请求体派生。
//
// 刻意排除 stream 字段：同一个请求无论流式与否，语义等价，但这里只服务
// 非流式路径，排除后能让「先流式再非流式」复用同一份结果。
func cacheKey(body []byte) string {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) == nil {
		delete(doc, "stream")
		delete(doc, "stream_options")
		if normalized, err := json.Marshal(doc); err == nil {
			sum := sha256.Sum256(normalized)
			return hex.EncodeToString(sum[:])
		}
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

func (c *responseCache) get(key string) ([]byte, bool) {
	if !c.Enabled() {
		return nil, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[key]
	if !ok {
		c.misses++
		return nil, false
	}
	if time.Since(it.at) > c.ttl {
		delete(c.items, key)
		c.misses++
		return nil, false
	}
	c.hits++
	return it.body, true
}

func (c *responseCache) put(key string, body []byte) {
	if !c.Enabled() || len(body) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.items) >= c.max {
		// 简单淘汰：删掉最早写入的一条。不追求 LRU 精度，
		// 缓存是省额度的手段，不是正确性依赖。
		var oldestKey string
		var oldest time.Time
		for k, v := range c.items {
			if oldestKey == "" || v.at.Before(oldest) {
				oldestKey, oldest = k, v.at
			}
		}
		if oldestKey != "" {
			delete(c.items, oldestKey)
			c.evicts++
		}
	}
	c.items[key] = cacheItem{body: body, at: time.Now()}
}

// Stats 缓存命中情况，进 healthz 便于观察收益。
func (c *responseCache) Stats() map[string]any {
	if c == nil {
		return map[string]any{"enabled": false}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	hit, miss := c.hits, c.misses
	var ratio float64
	if hit+miss > 0 {
		ratio = float64(hit) / float64(hit+miss)
	}
	return map[string]any{
		"enabled":     c.ttl > 0,
		"ttl_seconds": int(c.ttl.Seconds()),
		"entries":     len(c.items),
		"hits":        hit,
		"misses":      miss,
		"evicts":      c.evicts,
		"hit_ratio":   ratio,
	}
}
