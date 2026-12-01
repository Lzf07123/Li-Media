package web

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
)

func newTestHandler(t *testing.T) *Handler {
	t.Helper()
	handler, err := New()
	if err != nil {
		t.Fatalf("初始化静态处理器失败: %v", err)
	}
	return handler
}

func TestServeSPAFallbackNeverLeaksFilesystem(t *testing.T) {
	handler := newTestHandler(t)

	for _, path := range []string{
		"/",
		"/../../etc/passwd",
		"/%2e%2e/%2e%2e/etc/passwd",
		"/assets/missing.js",
	} {
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s 状态 = %d, want 200(SPA fallback)", path, recorder.Code)
		}
		if body := recorder.Body.String(); strings.Contains(body, "root:x:") {
			t.Fatalf("%s 泄露了文件系统内容", path)
		}
		if got := recorder.Header().Get("X-Content-Type-Options"); got != "nosniff" {
			t.Fatalf("%s 缺少安全头, got %q", path, got)
		}
		if got := recorder.Header().Get("Content-Security-Policy"); got == "" {
			t.Fatalf("%s 缺少 CSP", path)
		}
	}
}

func TestServeRejectsNonReadMethods(t *testing.T) {
	handler := newTestHandler(t)
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST 状态 = %d, want 405", recorder.Code)
	}
	if got := recorder.Header().Get("Allow"); got != "GET, HEAD" {
		t.Fatalf("Allow = %q", got)
	}
}

func TestServeIndexConditionalRequest(t *testing.T) {
	handler := newTestHandler(t)
	first := httptest.NewRecorder()
	handler.ServeHTTP(first, httptest.NewRequest(http.MethodGet, "/", nil))
	etag := first.Header().Get("ETag")
	if etag == "" {
		t.Fatal("index 响应缺少 ETag")
	}

	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request.Header.Set("If-None-Match", etag)
	second := httptest.NewRecorder()
	handler.ServeHTTP(second, request)
	if second.Code != http.StatusNotModified {
		t.Fatalf("协商缓存状态 = %d, want 304", second.Code)
	}
}

func TestServeHashedWASMRepresentations(t *testing.T) {
	const name = "limedia-frontend-0123456789abcdef_bg.wasm"
	payload := bytes.Repeat([]byte{0x00, 0x61, 0x73, 0x6d}, 512)
	handler, err := newHandler(fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html>")},
		name:         {Data: payload},
	})
	if err != nil {
		t.Fatal(err)
	}
	prepared := handler.gzipWASM[name]
	if len(prepared) == 0 {
		t.Fatal("WASM gzip 版本未在初始化时生成")
	}

	for _, test := range []struct {
		method, encoding string
		gzipped          bool
	}{
		{http.MethodGet, "br, gzip", true},
		{http.MethodGet, "gzip", true},
		{http.MethodGet, "gzip;q=0, *;q=1", false},
		{http.MethodGet, "br", false},
		{http.MethodHead, "gzip", true},
	} {
		request := httptest.NewRequest(test.method, "/"+name, nil)
		request.Header.Set("Accept-Encoding", test.encoding)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		header := response.Result().Header
		if response.Code != http.StatusOK || header.Get("Content-Type") != "application/wasm" ||
			header.Get("Cache-Control") != "public, max-age=31536000, immutable" ||
			header.Get("Vary") != "Accept-Encoding" {
			t.Fatalf("%s %q: status = %d, headers = %v", test.method, test.encoding, response.Code, header)
		}
		wantLength, wantEncoding := len(payload), ""
		if test.gzipped {
			wantLength, wantEncoding = len(prepared), "gzip"
		}
		if header.Get("Content-Encoding") != wantEncoding || header.Get("Content-Length") != strconv.Itoa(wantLength) {
			t.Fatalf("%s %q: incorrect representation headers %v", test.method, test.encoding, header)
		}
		if test.method == http.MethodHead {
			if response.Body.Len() != 0 {
				t.Fatal("HEAD 响应含有正文")
			}
			continue
		}
		body := response.Body.Bytes()
		if test.gzipped {
			if !bytes.Equal(body, prepared) {
				t.Fatal("gzip 响应与启动时准备的版本不一致")
			}
			reader, err := gzip.NewReader(bytes.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			body, err = io.ReadAll(reader)
			reader.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(body, payload) {
			t.Fatal("响应的 WASM 内容有误")
		}
	}
}
