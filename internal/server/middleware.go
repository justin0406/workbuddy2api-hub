package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/httpauth"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
)

// reservedPanelRoots 面板 path 不能占用的既有顶层路由首段（占了会被既有路由遮蔽
// 或反过来遮它）。WB-18：由 routes.go 的 handlerRoutes 表派生，不再手抄。
var reservedPanelRoots = buildReservedPanelRoots(handlerRoutes)

// NormalizePanelPath 归一化 panel.path：空 = "/panel"；否则必须以 / 开头、去掉尾
// 斜杠、每段只允许 [A-Za-z0-9_-]，且首段不能撞既有顶层路由。配置层与挂载点同一口径。
func NormalizePanelPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "/panel", nil
	}
	p = strings.TrimRight(p, "/")
	if p == "" {
		return "", fmt.Errorf("panel.path: %q 不能是根路径", raw)
	}
	if !strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("panel.path: %q 必须以 / 开头", raw)
	}
	segs := strings.Split(p[1:], "/")
	for _, seg := range segs {
		if seg == "" || strings.IndexFunc(seg, func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-')
		}) >= 0 {
			return "", fmt.Errorf("panel.path: %q 片段 %q 非法（只允许字母、数字、_、-）", raw, seg)
		}
	}
	if reservedPanelRoots[strings.ToLower(segs[0])] {
		return "", fmt.Errorf("panel.path: %q 与既有路由 /%s 冲突", raw, segs[0])
	}
	return p, nil
}

// panelAt 把面板的外部路径前缀改写成内部的 /panel 前缀：面板 mux、免鉴权白名单
// 与鉴权都按 /panel 写死，这里一次前缀替换就够了，内部一处不用动。
func panelAt(base string, panel http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, base+"/") {
			r = r.Clone(r.Context())
			r.URL.Path = "/panel" + r.URL.Path[len(base):]
			r.URL.RawPath = ""
		}
		panel.ServeHTTP(w, r)
	})
}

// isPanelPath 面板路径（挂在哪就是哪）与内部 /panel/ 一样豁免 IP 黑名单。
// 未挂面板时沿用缺省前缀口径（既有测试与裸用场景）。
func (h *Handler) isPanelPath(p string) bool {
	base := h.panelBase
	if base == "" {
		base = "/panel"
	}
	return strings.HasPrefix(p, base+"/")
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// 全局在途请求上限（SSE 写超时之外的兜底）：慢客户端 / 挂死的上游不再无限占
	// goroutine、上游连接与账号在途名额。/healthz 豁免，探活不能被业务流量挤掉。
	if !h.admitRequest(w, r) {
		return
	}
	defer h.inflightReq.Add(-1)
	// 在途 body 字节记账：读到的 body 在整个请求期间都占预算，请求结束统一归还。
	tr := &bodyTracker{}
	r = r.WithContext(context.WithValue(r.Context(), bodyTrackerKey{}, tr))
	defer h.releaseTrackedBody(tr)
	// 统一包一层 observer：既给 reqlog 记状态码，也让 panic 兜底能判断「响应是否已提交」。
	obs := &responseObserver{ResponseWriter: w}
	// SSE 逐帧设了写截止时间（upstream.TouchWriteDeadline）；请求结束清掉，
	// 免得同一条 keep-alive 连接上的下一个响应撞上残留的 deadline。
	defer func() { _ = http.NewResponseController(obs.ResponseWriter).SetWriteDeadline(time.Time{}) }()

	// 跨域：OPTIONS 预检就地应答（浏览器预检不带 Authorization，交给路由会被 401），
	// 其余响应先打上允许头，401/500 的错误体浏览器也能读到。只对 /v1/ 生效。
	corsAuth := h.corsAuthRequired()
	if handleCORSPreflight(obs, r, corsAuth) {
		return
	}
	setCORSHeaders(obs, r, corsAuth)
	// 入站 IP 黑名单（issue #244）：整站第一道闸，先于鉴权与请求日志——被拦的扫描
	// 流量不选号、不写日志（要的就是不再刷屏，记下来正是要被清掉的那种噪音）。
	// /healthz 与面板（无论挂在哪）豁免：坏规则不能让探活失败触发重启，也不能把
	// 运维自己关在门外（面板是唯一的在线恢复入口）。
	if p := r.URL.Path; p != "/healthz" && !strings.HasPrefix(p, "/healthz/") && !h.isPanelPath(p) && h.ipBlocked(r) {
		writeOpenAIError(obs, http.StatusForbidden, "ip_blocked", "client IP is blocked by gateway policy")
		return
	}
	if h.cfg.RequestLog != nil && r.Method == http.MethodPost && h.tracePaths[r.URL.Path] {
		trace := &requestTrace{id: reqlog.NewRequestID(), start: time.Now(), path: r.URL.Path}
		if h.loadLive().RecordClientInfo {
			trace.captureClientInfo(r)
		}
		r = r.WithContext(context.WithValue(r.Context(), requestTraceKey{}, trace))
		obs.Header().Set("X-Request-Id", trace.id)
		h.cfg.RequestLog.Begin()
		defer func() {
			status := obs.status
			if status == 0 {
				status = http.StatusOK
			}
			h.cfg.RequestLog.Record(trace.event(status))
		}()
		h.serveWithRecover(obs, r, obs)
		return
	}
	h.serveWithRecover(obs, r, obs)
}

// admitRequest 全局在途请求上限闸门。超限回 503 + Retry-After，不排队。
func (h *Handler) admitRequest(w http.ResponseWriter, r *http.Request) bool {
	limit := h.cfg.MaxConcurrentRequests
	if limit <= 0 {
		limit = defaultMaxConcurrentRequests
	}
	// 豁免探活、运维面板与 /metrics：业务长流/慢上传把 256 个在途名额打满时，
	// 面板（线上出问题时的在线恢复入口）与监控抓取不能被一起 503——与 IP 黑名单
	// 对面板的豁免同口径。
	if p := r.URL.Path; p == "/healthz" || strings.HasPrefix(p, "/healthz/") ||
		p == "/metrics" || h.isPanelPath(p) {
		return true
	}
	if cur := h.inflightReq.Add(1); cur > int64(limit) {
		h.inflightReq.Add(-1)
		w.Header().Set("Retry-After", "1")
		writeOpenAIError(w, http.StatusServiceUnavailable, "server_overloaded", "too many in-flight requests")
		return false
	}
	return true
}

// defaultMaxConcurrentRequests 全局在途请求数缺省上限。
const defaultMaxConcurrentRequests = 256

// serveWithRecover 分发到路由并在 panic 时兜底（请求链路零 panic 隔离）。
//
// handler 协程 panic 原本会：net/http 掐掉连接（客户端只看到 reset）、reqlog 把崩溃
// 请求记成 200（status 缺省值）。这里统一：记 500 + stack；响应未提交就直接回 500，
// 已提交（SSE 已开流）则补一条协议内 error 帧 + [DONE]，让客户端知道这轮失败了。
func (h *Handler) serveWithRecover(w http.ResponseWriter, r *http.Request, obs *responseObserver) {
	defer func() {
		rec := recover()
		if rec == nil {
			return
		}
		if err, ok := rec.(error); ok && errors.Is(err, http.ErrAbortHandler) {
			// 业务主动 abort（如视频成品超限后掐连接）：这是控制流不是崩溃，
			// 交回 net/http 按原语义处理（不记 500、不补帧）。
			panic(rec)
		}
		log.Printf("ERROR: [server] panic in %s %s: %v\n%s", r.Method, r.URL.Path, rec, debug.Stack())
		committed := obs != nil && obs.status != 0
		if obs != nil {
			// 记账按失败：崩溃请求不得被记成 200。
			obs.status = http.StatusInternalServerError
		}
		if !committed {
			writeOpenAIError(w, http.StatusInternalServerError, "internal_error", "internal server error")
			return
		}
		// 已知限制：已提交后的兜底帧固定是 OpenAI chat 形状，不感知 /v1/responses
		// （response.failed 事件）与 /v1/messages（Anthropic error 事件）的协议形态，
		// 也不会清理 responsesWriter 在途档案；协议适配器层自己的 recover 待后续统一。
		// 当前 /v1/responses、/v1/messages 的写超时已由各自 emit 与 Unwrap 双保险覆盖。
		_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"internal server error\",\"type\":\"server_error\"}}\n\ndata: [DONE]\n\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}()
	h.mux.ServeHTTP(w, r)
}

func (h *Handler) withAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// 具名调用方优先：配了 callers 的部署里，每个 key 有自己的 name 与限流。
		// 认不出具名身份时回落到全局 APIKey——全局 key 不受任何 per-caller 限流，
		// 它是运维自己的钥匙，给它加限流只会在排障时反咬。
		name, named := h.callers.identify(r)
		if named {
			release, err := h.callers.admit(name)
			if err != nil {
				w.Header().Set("Retry-After", "1")
				writeOpenAIError(w, http.StatusTooManyRequests, "rate_limit_exceeded", err.Error())
				return
			}
			defer release()
		} else if !httpauth.VerifyBearer(r, h.loadLive().APIKey) {
			writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "missing or invalid API key")
			return
		}
		// 把身份挂进 ctx：handler 里既要判这个 key 的模型白名单，又要在请求收口时
		// 把真实扣费记到它名下。名字（不是 key 原文）进 ctx，日志与 /status 都只认名字。
		if named {
			r = r.WithContext(context.WithValue(r.Context(), callerNameKey{}, name))
		}
		next(w, r)
	}
}

// SetCallers 热重载具名调用方。同名条目保留运行态计数（见 callerGates.replace）。
func (h *Handler) SetCallers(limits []CallerLimit) {
	if h == nil || h.callers == nil {
		return
	}
	h.callers.replace(limits)
}
