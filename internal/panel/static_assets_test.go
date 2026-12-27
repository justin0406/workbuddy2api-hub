package panel

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/andybalholm/brotli"
)

// TestStaticAssetsFingerprintImmutablePrecompressed 静态资源（panel.css / theme.js /
// app.js / js 模块）带内容指纹 URL + immutable 长缓存 + 预压缩（br/gzip），
// HTML 保持 no-store 且不再内联 CSS。
func TestStaticAssetsFingerprintImmutablePrecompressed(t *testing.T) {
	p := newTestPanel()

	get := func(path, ae string) *httptest.ResponseRecorder {
		r := newLoopbackRequest("GET", path, nil)
		if ae != "" {
			r.Header.Set("Accept-Encoding", ae)
		}
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, r)
		return rec
	}
	decodeBody := func(t *testing.T, rec *httptest.ResponseRecorder, enc string) []byte {
		t.Helper()
		switch enc {
		case "br":
			if rec.Header().Get("Content-Encoding") != "br" {
				t.Fatalf("Content-Encoding=%q want br", rec.Header().Get("Content-Encoding"))
			}
			b, err := io.ReadAll(brotli.NewReader(rec.Body))
			if err != nil {
				t.Fatalf("brotli decode: %v", err)
			}
			return b
		case "gzip":
			if rec.Header().Get("Content-Encoding") != "gzip" {
				t.Fatalf("Content-Encoding=%q want gzip", rec.Header().Get("Content-Encoding"))
			}
			zr, err := gzip.NewReader(rec.Body)
			if err != nil {
				t.Fatalf("gzip reader: %v", err)
			}
			defer zr.Close()
			b, err := io.ReadAll(zr)
			if err != nil {
				t.Fatalf("gzip decode: %v", err)
			}
			return b
		default:
			if ce := rec.Header().Get("Content-Encoding"); ce != "" {
				t.Fatalf("未声明 Accept-Encoding 不应压缩，得到 %q", ce)
			}
			return rec.Body.Bytes()
		}
	}

	cases := []struct {
		path string
		body []byte
	}{
		{"/panel/panel.css", panelCSS},
		{"/panel/theme.js", themeJS},
		{"/panel/app.js", appJSWithImports},
	}
	for _, c := range cases {
		plain := get(c.path, "")
		if plain.Code != 200 {
			t.Fatalf("%s code=%d", c.path, plain.Code)
		}
		if cc := plain.Header().Get("Cache-Control"); cc != immutableCacheControl {
			t.Errorf("%s Cache-Control=%q want %q", c.path, cc, immutableCacheControl)
		}
		if !strings.Contains(plain.Header().Get("Vary"), "Accept-Encoding") {
			t.Errorf("%s 缺 Vary: Accept-Encoding", c.path)
		}
		raw := decodeBody(t, plain, "")
		if !bytes.Equal(raw, c.body) {
			t.Errorf("%s 原文响应与服务字节不一致（len %d vs %d）", c.path, len(raw), len(c.body))
		}
		if !bytes.Equal(decodeBody(t, get(c.path, "gzip"), "gzip"), raw) {
			t.Errorf("%s gzip 解压结果与原文不一致", c.path)
		}
		if !bytes.Equal(decodeBody(t, get(c.path, "br"), "br"), raw) {
			t.Errorf("%s br 解压结果与原文不一致", c.path)
		}
		// 同时接受 br 与 gzip 优先 br；br q=0 时回退 gzip。
		if enc := get(c.path, "br, gzip").Header().Get("Content-Encoding"); enc != "br" {
			t.Errorf("%s 应优先 br，得到 %q", c.path, enc)
		}
		if enc := get(c.path, "br;q=0, gzip").Header().Get("Content-Encoding"); enc != "gzip" {
			t.Errorf("%s br q=0 应回退 gzip，得到 %q", c.path, enc)
		}
	}

	// js 模块同样预压缩且 immutable。
	names, err := panelJSModuleNames()
	if err != nil || len(names) == 0 {
		t.Fatalf("modules: %v", err)
	}
	mod := get("/panel/js/"+names[0], "br")
	if mod.Code != 200 || mod.Header().Get("Content-Encoding") != "br" || mod.Header().Get("Cache-Control") != immutableCacheControl {
		t.Errorf("模块 %s 响应头异常: code=%d enc=%q cc=%q", names[0], mod.Code, mod.Header().Get("Content-Encoding"), mod.Header().Get("Cache-Control"))
	}
	if !bytes.Equal(decodeBody(t, mod, "br"), panelModuleServed[names[0]]) {
		t.Errorf("模块 %s br 解压内容不一致", names[0])
	}

	// HTML：no-store、引用指纹化 panel.css、不再内联 <style>；同样支持预压缩。
	page := get("/panel/", "gzip")
	if cc := page.Header().Get("Cache-Control"); cc != "no-store" {
		t.Errorf("HTML Cache-Control=%q want no-store", cc)
	}
	html := string(decodeBody(t, page, "gzip"))
	if html != string(indexHTML) {
		t.Error("HTML gzip 解压结果与 indexHTML 不一致")
	}
	if !strings.Contains(html, `href="panel.css?v=`+fingerprint(panelCSS)+`"`) {
		t.Error("HTML 未引用带内容指纹的 panel.css")
	}
	if strings.Contains(html, "<style>") {
		t.Error("HTML 仍包含内联 <style> 块")
	}
	// CSS 资源对外不需要鉴权，但带口令模式下也必须公开（否则首屏无样式）。
	if !strings.Contains(string(indexHTML), `href="panel.css?v=`) {
		t.Error("panel.css 未注入指纹")
	}
}

// TestCSSExternalizedSize 外提后 HTML 明显小于原内联版（约 197KB → 约 115KB），
// 且 CSS 内不再残留 HTML 结构标签以外的秘密/脚本。
func TestCSSExternalizedSize(t *testing.T) {
	if len(panelCSS) < 50<<10 {
		t.Fatalf("panel.css 过小（%d 字节），可能外提不完整", len(panelCSS))
	}
	if len(indexHTML) > 140<<10 {
		t.Fatalf("index.html 仍达 %d 字节（CSS 未完全外提？）", len(indexHTML))
	}
	if strings.Contains(string(panelCSS), "<script") {
		t.Error("panel.css 含 <script")
	}
}
