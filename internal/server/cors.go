package server

import (
	"net/http"
	"net/url"
	"strings"
)

// corsScope 哪些路径前缀允许跨域。
//
// 只放 API 面（/v1/），不放面板：面板是同源页面，允许跨域只会把「用别的站点
// 直接读面板运维数据」变成可能。健康检查也不放——外部监控不需要浏览器跨域。
const corsOriginAny = "*"

// corsAllowedHeaders 预检时回给浏览器的允许头。除 OpenAI 的 Authorization 与
// Content-Type，还列 Anthropic 的 x-api-key / anthropic-version / anthropic-beta
// 与 DSH 一类客户端常用的 x-stainless-*（SDK 自动带）。
//
// 不反射请求里的 Access-Control-Request-Headers：那等于「客户端说想带什么就允许
// 什么」，一个允许了 Authorization 的端点没必要连 Cookie 也放行。
const corsAllowedHeaders = "Authorization, Content-Type, x-api-key, anthropic-version, anthropic-beta, x-buddyhub-session-id"

// corsAllowedMethods 跨域可用的方法。PUT/PATCH 网关没有对应端点，不列。
const corsAllowedMethods = "GET, POST, DELETE, OPTIONS"

// corsMaxAge 预检缓存秒数：10 分钟。再长浏览器会拿旧策略跑，再短每次请求都多一跳。
const corsMaxAge = "600"

// corsScoped 该路径是否在跨域白名单内。
func corsScoped(path string) bool {
	return strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/v1beta/")
}

// wantsCORS 只有带 Origin 的请求才是浏览器发起的跨域请求；命令行客户端不带 Origin，
// 硬塞 Access-Control-* 只是给每个响应加几十字节的噪音。
func wantsCORS(r *http.Request) bool {
	return r.Header.Get("Origin") != ""
}

// corsAuthRequired 网关是否配置了鉴权（全局 API Key 或具名调用方）。
//
// 没配鉴权时浏览器无法区分「本机文件页」与别人的沙箱 iframe——两者的 Origin
// 都是 "null"，file:// / app:// 同理；此时再把来源放开，等于让任意网页读一个
// 不鉴权的网关。有鉴权时 Authorization 头就是边界（不是 Cookie），"*" 仍可缓存。
func (h *Handler) corsAuthRequired() bool {
	if strings.TrimSpace(h.loadLive().APIKey) != "" {
		return true
	}
	return h.callers != nil && h.callers.hasAny()
}

// corsOriginAllowed 该 Origin 是否允许拿跨域响应头。
//
//   - 有鉴权：全部放行（响应可被任意前端缓存复用，不存在 Cookie CSRF 面）；
//   - 无鉴权：只放行本机 http(s) 页面；"null" / file:// / app:// 与远端站点一律不放，
//     避免一个下载来的 HTML 或第三方页面直接读走本机网关数据。
func corsOriginAllowed(origin string, authRequired bool) bool {
	if authRequired {
		return true
	}
	if origin == "null" || strings.HasPrefix(origin, "file://") || strings.HasPrefix(origin, "app://") {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	switch u.Hostname() {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}

// setCORSHeaders 给实际响应打上允许头。
//
// 用 "*" 而不是回显 Origin：本网关的鉴权靠 Authorization 头（不是 Cookie），
// 因此不存在「带上用户 Cookie 被任意站点读」的 CSRF 面；返回 "*" 还能让响应
// 被任意前端缓存复用，不需要按 Origin 分叉。
func setCORSHeaders(w http.ResponseWriter, r *http.Request, authRequired bool) {
	if !corsScoped(r.URL.Path) || !wantsCORS(r) {
		return
	}
	if !corsOriginAllowed(r.Header.Get("Origin"), authRequired) {
		return
	}
	h := w.Header()
	h.Set("Access-Control-Allow-Origin", corsOriginAny)
	h.Set("Access-Control-Allow-Headers", corsAllowedHeaders)
	h.Set("Access-Control-Allow-Methods", corsAllowedMethods)
	if r.Method == http.MethodOptions {
		h.Set("Access-Control-Max-Age", corsMaxAge)
	}
}

// handleCORSPreflight OPTIONS 预检就地应答，不进路由、不鉴权。
//
// 预检请求不带 Authorization（浏览器规范如此），若交给路由会先被 withAuth 401，
// 浏览器随后把真正的 POST 也判成失败。返回 204 + 允许头即可。
// 非白名单路径返回 false，交给正常路由。
func handleCORSPreflight(w http.ResponseWriter, r *http.Request, authRequired bool) bool {
	if r.Method != http.MethodOptions || !corsScoped(r.URL.Path) {
		return false
	}
	if !wantsCORS(r) {
		// 不带 Origin 的 OPTIONS：不是浏览器预检，按不支持的方法回 405。
		w.Header().Set("Allow", corsAllowedMethods)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return true
	}
	if !corsOriginAllowed(r.Header.Get("Origin"), authRequired) {
		// 来源不在白名单：不写 CORS 头，交回正常路由（而不是假装预检成功，
		// 让浏览器误以为后续真实请求也能发）。
		return false
	}
	setCORSHeaders(w, r, authRequired)
	w.WriteHeader(http.StatusNoContent)
	return true
}
