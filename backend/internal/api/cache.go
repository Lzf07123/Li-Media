// cache.go 进程内 TTL 缓存:仅缓存匿名 GET 的公开读端点。
//
// 带 Cookie/Authorization 与 random 排序一律绕过;TTL 15s 与公开列表
// 的 Cache-Control 对齐。写入时清理过期条目,满额时淘汰最早到期的条目。
package api

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	maxCachedResponses    = 64
	maxCachedResponseSize = 256 * 1024
)

// cacheablePath 判定是否进入缓存白名单。
func cacheablePath(path string) bool {
	if path == "/api/v1/memories" {
		return true
	}
	if path == "/api/v1/memories/public-counts" {
		return true
	}
	// 详情:/api/v1/memories/{uuid},不匹配 /thumbnail、/file、/stream 等子路径。
	if strings.HasPrefix(path, "/api/v1/memories/") {
		rest := strings.TrimPrefix(path, "/api/v1/memories/")
		return rest != "" && !strings.Contains(rest, "/")
	}
	return false
}

type cacheEntry struct {
	status  int
	body    []byte
	header  http.Header
	expires time.Time
}

// TTLResponseCache 公开读端点的短期响应缓存。
type TTLResponseCache struct {
	TTL time.Duration

	mu      sync.Mutex
	entries map[string]cacheEntry
}

func NewTTLResponseCache(ttl time.Duration) *TTLResponseCache {
	return &TTLResponseCache{TTL: ttl, entries: make(map[string]cacheEntry)}
}

// Middleware 包装下游处理器。缓存键 = path + query。
func (c *TTLResponseCache) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !c.cacheable(r) {
			next.ServeHTTP(w, r)
			return
		}
		key := r.URL.Path + "?" + r.URL.RawQuery

		c.mu.Lock()
		entry, ok := c.entries[key]
		if ok && !time.Now().Before(entry.expires) {
			delete(c.entries, key)
			ok = false
		}
		c.mu.Unlock()
		if ok {
			w.Header().Set("X-Cache", "HIT")
			for name, values := range entry.header {
				for _, value := range values {
					w.Header().Add(name, value)
				}
			}
			w.WriteHeader(entry.status)
			_, _ = w.Write(entry.body)
			return
		}

		// MISS 必须先于下游 WriteHeader,否则诊断头被丢弃。
		w.Header().Set("X-Cache", "MISS")
		recorder := &cacheRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(recorder, r)

		if recorder.status == http.StatusOK && !recorder.tooLarge && !responseNoStore(recorder.Header()) {
			// 只保存此处公开 JSON 响应的实体头。外层中间件逐请求设置 CORS 和安全头。
			header := make(http.Header)
			for _, name := range []string{"Content-Type", "Cache-Control"} {
				for _, value := range recorder.Header().Values(name) {
					header.Add(name, value)
				}
			}
			c.store(key, cacheEntry{
				status: recorder.status,
				body:   recorder.body,
				header: header,
			})
		}
	})
}

func (c *TTLResponseCache) store(key string, entry cacheEntry) {
	c.mu.Lock()
	defer c.mu.Unlock()

	now := time.Now()
	delete(c.entries, key)
	var oldestKey string
	var oldestExpiry time.Time
	for existingKey, existing := range c.entries {
		if !now.Before(existing.expires) {
			delete(c.entries, existingKey)
			continue
		}
		if oldestExpiry.IsZero() || existing.expires.Before(oldestExpiry) {
			oldestKey, oldestExpiry = existingKey, existing.expires
		}
	}
	if len(c.entries) >= maxCachedResponses {
		delete(c.entries, oldestKey)
	}
	entry.expires = now.Add(c.TTL)
	c.entries[key] = entry
}

func responseNoStore(header http.Header) bool {
	for _, value := range header.Values("Cache-Control") {
		for directive := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(directive), "no-store") {
				return true
			}
		}
	}
	return false
}

// cacheable 定义匿名公开读的绕过条件。
func (c *TTLResponseCache) cacheable(r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	if !cacheablePath(r.URL.Path) {
		return false
	}
	if r.Header.Get("Authorization") != "" || len(r.Cookies()) > 0 {
		return false
	}
	// random 排序按访问种子返回不同顺序,缓存只会浪费空间。
	if r.URL.Query().Get("sort") == "random" {
		return false
	}
	return true
}

// cacheRecorder 记录状态码与响应体;不拦截 Flush/Stream 语义,
// 因为白名单端点都是小 JSON。
type cacheRecorder struct {
	http.ResponseWriter
	status   int
	body     []byte
	tooLarge bool
}

func (r *cacheRecorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

func (r *cacheRecorder) Write(p []byte) (int, error) {
	if !r.tooLarge {
		if len(p) > maxCachedResponseSize-len(r.body) {
			r.body = nil
			r.tooLarge = true
		} else {
			r.body = append(r.body, p...)
		}
	}
	return r.ResponseWriter.Write(p)
}
