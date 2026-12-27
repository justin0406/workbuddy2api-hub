package server

import (
	"net/http"
	"strings"
)

// routeSpec 是表驱动的路由注册项（WB-18）：把「mux 注册 / trace 判定（旧 isChatEntry）/
// 面板保留根（旧 reservedPanelRoots）」三个手抄清单收敛到同一张表，新增路由只改
// 这里一处，不会再出现「注册了端点却静默无 trace/归档」的漂移。
//
//   - pattern：http.ServeMux 模式（"METHOD /path"）；
//   - build：按 Handler 构造最终 handler（含鉴权包装）；
//   - trace：是否挂 requestTrace（旧 isChatEntry 口径：任何被代理到上游的 POST）；
//   - enabled：条件注册（nil = 总是注册；如 admin/metrics 由 Config 开关控制）。
type routeSpec struct {
	pattern string
	build   func(h *Handler) http.HandlerFunc
	trace   bool
	enabled func(h *Handler) bool
}

// handlerRoutes 全部路由的单一事实来源（顺序不影响 ServeMux 语义；保留原有注册顺序
// 便于对照阅读）。面板路由依赖运行期 PanelPath 归一化，留在 NewHandler 尾部注册。
var handlerRoutes = []routeSpec{
	{"POST /v1/chat/completions", func(h *Handler) http.HandlerFunc { return h.withAuth(h.chatCompletions) }, true, nil},
	{"POST /v1/responses", func(h *Handler) http.HandlerFunc { return h.withAuth(h.responses) }, true, nil},
	// Codex 客户端在 supports_websockets/prefer_websockets 时先探 GET /v1/responses 升级 WS。
	// 本网关不做连接内 previous_response_id 复用，回 426 让它立刻粘性回落 HTTPS。
	{"GET /v1/responses", func(h *Handler) http.HandlerFunc { return h.withAuth(h.responsesWebsocketUnsupported) }, false, nil},
	// Responses 子资源：只有显式 store=true（或带 previous_response_id 续链）的请求
	// 才有档案，其余一律 404（见 responses.go 的 responses_store 段落）。
	{"GET /v1/responses/{response_id}", func(h *Handler) http.HandlerFunc { return h.withAuth(h.responsesGet) }, false, nil},
	{"DELETE /v1/responses/{response_id}", func(h *Handler) http.HandlerFunc { return h.withAuth(h.responsesDelete) }, false, nil},
	{"POST /v1/responses/{response_id}/cancel", func(h *Handler) http.HandlerFunc { return h.withAuth(h.responsesCancel) }, false, nil},
	{"GET /v1/responses/{response_id}/input_items", func(h *Handler) http.HandlerFunc { return h.withAuth(h.responsesInputItems) }, false, nil},
	{"POST /v1/images/generations", func(h *Handler) http.HandlerFunc {
		return h.withAuth(func(w http.ResponseWriter, r *http.Request) { h.images(w, r, false) })
	}, true, nil},
	{"POST /v1/images/edits", func(h *Handler) http.HandlerFunc {
		return h.withAuth(func(w http.ResponseWriter, r *http.Request) { h.images(w, r, true) })
	}, true, nil},
	// 视频生成：上游 /v2/videos/* 是异步任务，网关拆成「提交 / 查任务」两个入口
	// （同步等待由 wait / timeout_seconds 控制），见 videos.go 文件头。
	// POST /v1/videos 与 GET /v1/videos/{id}/content 是 OpenAI Videos 资源的标准路径，
	// 与下面三条自解释路径共用同一份实现（OpenAI 那套已于 2026-09-24 关停，形状仍在 SDK 里）。
	{"POST /v1/videos", func(h *Handler) http.HandlerFunc { return h.withAuth(h.videos) }, true, nil},
	{"POST /v1/videos/generations", func(h *Handler) http.HandlerFunc { return h.withAuth(h.videos) }, true, nil},
	{"POST /v1/videos/tasks", func(h *Handler) http.HandlerFunc { return h.withAuth(h.videoTasks) }, true, nil},
	{"GET /v1/videos/{task_id}/content", func(h *Handler) http.HandlerFunc { return h.withAuth(h.videoContent) }, false, nil},
	{"GET /v1/videos/{task_id}", func(h *Handler) http.HandlerFunc { return h.withAuth(h.videoTask) }, false, nil},
	{"POST /v1/3d/generations", func(h *Handler) http.HandlerFunc { return h.withAuth(h.threeDGenerations) }, true, nil},
	{"POST /v1/3d/tasks", func(h *Handler) http.HandlerFunc { return h.withAuth(h.threeDTasks) }, true, nil},
	{"GET /v1/3d/{job_id}", func(h *Handler) http.HandlerFunc { return h.withAuth(h.threeDTasks) }, false, nil},
	// MCP（Streamable HTTP 子集，JSON-RPC 2.0）：把本网关的媒体能力做成工具面，见 mcp.go。
	{"POST /mcp", func(h *Handler) http.HandlerFunc { return h.withAuth(h.mcpPost) }, false, nil},
	{"GET /mcp", func(h *Handler) http.HandlerFunc { return h.mcpMethodNotAllowed }, false, nil},
	// 实验特性：OpenAI 兼容嵌入（features.embeddings_enabled，默认关闭；关着时回 403）。
	{"POST /v1/embeddings", func(h *Handler) http.HandlerFunc { return h.withAuth(h.embeddings) }, true, nil},
	// 实验特性：水印裁切（features.watermark_strip_enabled，默认关闭；关着时回 403）。
	{"POST /v1/images/strip-watermark", func(h *Handler) http.HandlerFunc { return h.withAuth(h.watermarkStrip) }, false, nil},
	// 实验特性：官方语音端点（features.tts_enabled / asr_enabled，默认关闭；关着时回 403）。
	// 协议来自官方桌面端包的静态反查（见 upstream/speech.go 文件头），已用真号跑通 TTS→ASR。
	{"POST /v1/audio/speech", func(h *Handler) http.HandlerFunc { return h.withAuth(h.speech) }, true, nil},
	{"POST /v1/audio/transcriptions", func(h *Handler) http.HandlerFunc { return h.withAuth(h.transcriptions) }, true, nil},
	{"POST /v1/messages", func(h *Handler) http.HandlerFunc { return h.withAnthropicAuth(h.messages) }, true, nil},
	{"POST /messages", func(h *Handler) http.HandlerFunc { return h.withAnthropicAuth(h.messages) }, true, nil},
	// Claude Code 上下文将满时会调官方计数端点，上游没有对应接口，这里本地估算
	// （见 messages.go:countTokens）。缺这个端点客户端直接报错。
	{"POST /v1/messages/count_tokens", func(h *Handler) http.HandlerFunc { return h.withAnthropicAuth(h.countTokens) }, false, nil},
	{"POST /messages/count_tokens", func(h *Handler) http.HandlerFunc { return h.withAnthropicAuth(h.countTokens) }, false, nil},
	// 官方 agenttool 联网检索/抓页的网关透传（非对话端点，与 images 同套取号/失败处置）。
	{"POST /v1/search", func(h *Handler) http.HandlerFunc { return h.withAuth(h.search) }, true, nil},
	// DeepSeek Fetch API 形状（DSH 的 web-deepseek-api 把 /search 与 /fetch 指向同一 base）。
	{"POST /v1/fetch", func(h *Handler) http.HandlerFunc { return h.withAuth(h.fetch) }, true, nil},
	// DeepSeek 官方形状的别名：官方文档的端点是 {base}/v1/tools/search 与
	// {base}/v1/tools/fetch，与上面两条同一份实现（形状差异见 search.go 的兼容层）。
	// 别名不是「风格冗余」：dsh-free-search 的 deepseekToolsEndpoint() 会把用户填的
	// .../v1 强制改写成 .../v1/tools/search，用户无法靠配置绕开；照官方文档填 base
	// 的客户端同样只会打这个路径。缺了它，这些调用方只能靠「粘贴完整端点」绕。
	{"POST /v1/tools/search", func(h *Handler) http.HandlerFunc { return h.withAuth(h.search) }, true, nil},
	{"POST /v1/tools/fetch", func(h *Handler) http.HandlerFunc { return h.withAuth(h.fetch) }, true, nil},
	// POST /v2/chat/busy：官方客户端的「模型忙」预检（国区上游 200、国际版上游 404，
	// 见 busy.go 文件头）。本地按池台账算，不打上游。
	{"POST /v2/chat/busy", func(h *Handler) http.HandlerFunc { return h.withAuth(h.chatBusy) }, false, nil},
	// /v1/models 是双协议共用端点：Anthropic 官方 SDK 用 x-api-key，
	// OpenAI 系客户端用 Bearer，两种携带方式都必须放行（见 withDualAuth）。
	{"GET /v1/models", func(h *Handler) http.HandlerFunc { return h.withDualAuth(h.models) }, false, nil},
	// Codex 原生模型目录（issue #406）：{"models":[...]}，供 Codex 桌面端的 model_catalog_url 拉取。
	{"GET /codex/models", func(h *Handler) http.HandlerFunc { return h.withAuth(h.codexModels) }, false, nil},
	{"GET /v1/capacity", func(h *Handler) http.HandlerFunc { return h.withAuth(h.capacity) }, false, nil},
	{"GET /status", func(h *Handler) http.HandlerFunc { return h.withAuth(h.status) }, false, nil},
	{"GET /healthz", func(h *Handler) http.HandlerFunc { return h.healthz }, false, nil},
	// 认证债务 / 代理池健康是两条独立的告警维度：用 HTTP 状态码给 Kuma 这类探活直接用，
	// 不必依赖 JSON path 查询（不同版本面板的 JSON 断言支持不一致）。
	{"GET /healthz/auth", func(h *Handler) http.HandlerFunc { return h.healthzAuth }, false, nil},
	{"GET /healthz/proxy", func(h *Handler) http.HandlerFunc { return h.healthzProxy }, false, nil},
	{"POST /admin/tasks/{name}/run", func(h *Handler) http.HandlerFunc {
		return h.withAuth(h.audit("task.run", auditPathValue("name"), h.adminTaskRun))
	}, false, func(h *Handler) bool { return h.cfg.AdminEnabled }},
	{"GET /metrics", func(h *Handler) http.HandlerFunc { return h.withAuth(h.promMetrics) }, false, func(h *Handler) bool { return h.cfg.MetricsEnabled }},
}

// routePath 取 pattern 的路径部分（去掉 "METHOD " 前缀）。
func routePath(pattern string) string {
	if i := strings.IndexByte(pattern, ' '); i >= 0 {
		return pattern[i+1:]
	}
	return pattern
}

// buildReservedPanelRoots 从路由表派生面板 path 不能占用的顶层首段（WB-18：与
// 旧手抄 reservedPanelRoots 同集合：v1/v2/admin/healthz/metrics/status/mcp/messages/codex）。
func buildReservedPanelRoots(specs []routeSpec) map[string]bool {
	roots := map[string]bool{}
	for _, sp := range specs {
		p := strings.TrimPrefix(routePath(sp.pattern), "/")
		if i := strings.IndexByte(p, '/'); i >= 0 {
			p = p[:i]
		}
		if p != "" {
			roots[strings.ToLower(p)] = true
		}
	}
	return roots
}
