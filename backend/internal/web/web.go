// Package web 内嵌前端构建产物,单容器部署时由 Go 直接托管静态资源。
//
// 职责:SPA fallback、安全头、gzip、逐资源缓存策略;派生缩略图磁盘缓存
// 不在静态层复刻——缩略图响应本身带 immutable 一年缓存,浏览器侧已命中,
// 服务端缓存收益仅在首次并发,性能对比见 docs/rewrite-performance.md。
package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"

	"limedia/backend/internal/httpx"
)

// dist 由构建期注入(Docker 多阶段:trunk 产物复制到本目录);
// 仓库只保留 .gitkeep 占位,保证开发机 go build 可用。
//
//go:embed all:dist
var distFS embed.FS

var compressibleExt = map[string]bool{
	".html": true, ".js": true, ".css": true, ".wasm": true,
	".json": true, ".svg": true, ".txt": true, ".map": true,
}

// Handler 返回静态资源处理器;根路由兜底到 SPA。
type Handler struct {
	files fs.FS
	// indexHTML 预读,SPA fallback 与 / 共用。
	indexHTML []byte
	// indexETag 基于内容哈希,配合 no-cache 做协商缓存。
	indexETag string
	// 带内容哈希的 WASM 在启动时压缩一次。
	gzipWASM map[string][]byte
}

func New() (*Handler, error) {
	sub, err := fs.Sub(distFS, "dist")
	if err != nil {
		return nil, err
	}
	return newHandler(sub)
}

func newHandler(files fs.FS) (*Handler, error) {
	index, err := fs.ReadFile(files, "index.html")
	if err != nil {
		// 占位构建(仓库 .gitkeep)时给可读提示,而不是 500。
		index = []byte("<!doctype html><meta charset=utf-8><title>Li&Media</title>" +
			"<p>前端产物未嵌入:请用 Docker 构建,或在 frontend 下运行 trunk build 后复制 dist。</p>")
	}
	sum := sha256.Sum256(index)
	wasmPaths, err := fs.Glob(files, "*.wasm")
	if err != nil {
		return nil, err
	}
	gzipWASM := make(map[string][]byte)
	for _, name := range wasmPaths {
		if !hashedAsset(name) {
			continue
		}
		compressed, err := gzipFile(files, name)
		if err != nil {
			return nil, fmt.Errorf("压缩前端资源 %s: %w", name, err)
		}
		gzipWASM[name] = compressed
	}
	return &Handler{
		files:     files,
		indexHTML: index,
		indexETag: `"` + hex.EncodeToString(sum[:8]) + `"`,
		gzipWASM:  gzipWASM,
	}, nil
}

func gzipFile(files fs.FS, name string) ([]byte, error) {
	file, err := files.Open(name)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	var compressed bytes.Buffer
	writer := gzip.NewWriter(&compressed)
	if _, err := io.Copy(writer, file); err != nil {
		return nil, err
	}
	if err := writer.Close(); err != nil {
		return nil, err
	}
	return compressed.Bytes(), nil
}

// ServeHTTP 满足 http.Handler;路径不存在时回退 index.html(SPA 路由)。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.Serve(w, r)
}

// Serve 处理静态文件请求;路径不存在时回退 index.html(SPA 路由)。
func (h *Handler) Serve(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// 全局中间件已统一设置;本处理器单独挂载时也要自带(兜底)。
	httpx.SetSecurityHeaders(w)
	httpx.ApplyHSTS(w, r)

	clean := path.Clean("/" + r.URL.Path)
	rel := strings.TrimPrefix(clean, "/")

	if rel == "" || rel == "index.html" {
		h.serveIndex(w, r)
		return
	}

	info, err := fs.Stat(h.files, rel)
	if err != nil || info.IsDir() {
		// SPA fallback:前端路由(/admin、/memories/:id)交给 index.html。
		h.serveIndex(w, r)
		return
	}

	// 带内容哈希的构建产物可长期缓存;其余(如 favicon)一天。
	if hashedAsset(rel) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=86400")
	}
	w.Header().Set("Content-Type", contentTypeFor(rel))
	if compressed, ok := h.gzipWASM[rel]; ok {
		h.serveWASM(w, r, rel, info.Size(), compressed)
		return
	}
	data, err := fs.ReadFile(h.files, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	writeMaybeGzip(w, r, data)
}

func (h *Handler) serveWASM(w http.ResponseWriter, r *http.Request, rel string, size int64, compressed []byte) {
	w.Header().Add("Vary", "Accept-Encoding")
	if acceptsGzip(r) {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Set("Content-Length", strconv.Itoa(len(compressed)))
		if r.Method == http.MethodGet {
			_, _ = w.Write(compressed)
		}
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
	if r.Method == http.MethodHead {
		return
	}
	file, err := h.files.Open(rel)
	if err != nil {
		w.Header().Del("Content-Length")
		http.NotFound(w, r)
		return
	}
	defer file.Close()
	_, _ = io.Copy(w, file)
}

func (h *Handler) serveIndex(w http.ResponseWriter, r *http.Request) {
	// index 必须每次协商,发布新版本立即生效。
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", h.indexETag)
	if r.Header.Get("If-None-Match") == h.indexETag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	writeMaybeGzip(w, r, h.indexHTML)
}

// hashedAsset trunk 的输出文件名含 16 位十六进制哈希(-<hash>.)。
func hashedAsset(rel string) bool {
	base := path.Base(rel)
	dot := strings.LastIndex(base, ".")
	if dot < 0 {
		return false
	}
	stem := base[:dot]
	if base[dot:] == ".wasm" {
		// wasm-bindgen 生成的文件以 -<hash>_bg.wasm 结尾。
		stem = strings.TrimSuffix(stem, "_bg")
	}
	dash := strings.LastIndex(stem, "-")
	if dash < 0 || len(stem)-dash-1 != 16 {
		return false
	}
	_, err := hex.DecodeString(stem[dash+1:])
	return err == nil
}

func contentTypeFor(rel string) string {
	switch path.Ext(rel) {
	case ".html":
		return "text/html; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".wasm":
		return "application/wasm"
	case ".json", ".map":
		return "application/json"
	case ".svg":
		return "image/svg+xml"
	case ".webp":
		return "image/webp"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".ico":
		return "image/x-icon"
	default:
		return http.DetectContentType(relBytes(rel))
	}
}

// relBytes 仅用于 DetecContentType 的兜底(无意义的短串即可)。
func relBytes(rel string) []byte { return []byte(rel) }

// writeMaybeGzip 对可压缩类型且 >1KB 的响应做 gzip;Vary 保证缓存正确分键。
func writeMaybeGzip(w http.ResponseWriter, r *http.Request, data []byte) {
	ext := path.Ext(r.URL.Path)
	if ext == "" {
		ext = ".html"
	}
	canGzip := compressibleExt[ext] && len(data) > 1024 && acceptsGzip(r)
	w.Header().Add("Vary", "Accept-Encoding")
	if !canGzip {
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
		return
	}
	gz := gzip.NewWriter(w)
	w.Header().Set("Content-Encoding", "gzip")
	_, err := gz.Write(data)
	if err == nil {
		err = gz.Close()
	}
	if err != nil {
		// 头已发出,只能中断;记录由 http.Server.ErrorLog 兜底。
		return
	}
}

func acceptsGzip(r *http.Request) bool {
	allowWildcard := false
	for _, value := range r.Header.Values("Accept-Encoding") {
		for item := range strings.SplitSeq(value, ",") {
			encoding, params, _ := strings.Cut(item, ";")
			encoding = strings.ToLower(strings.TrimSpace(encoding))
			if encoding != "gzip" && encoding != "*" {
				continue
			}
			quality := 1.0
			if key, q, ok := strings.Cut(params, "="); ok && strings.EqualFold(strings.TrimSpace(key), "q") {
				quality, _ = strconv.ParseFloat(strings.TrimSpace(q), 64)
			}
			allowed := quality > 0 && quality <= 1
			if encoding == "gzip" {
				return allowed
			}
			allowWildcard = allowed
		}
	}
	return allowWildcard
}
