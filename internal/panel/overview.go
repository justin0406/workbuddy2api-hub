// overview.go 面板概览、日志/错误汇总、请求事件与积分历史接口（WB-C-20 自 panel.go 拆出，逻辑未改）。
package panel

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/reqlog"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// expiringSoonWindow 返回调度器当前生效的快过期路由窗口；测试面板无调度器时返回 0。
func (p *Panel) expiringSoonWindow() time.Duration {
	if p.cfg.Scheduler == nil {
		return 0
	}
	return p.cfg.Scheduler.ExpiringSoonWindow()
}

// poolExpiryBuckets 把 upstream 的按日到期批次转换为 pool 结构。两个包字段同构，
// 手工转换是为了不让底层 pool 反向依赖 upstream。
func poolExpiryBuckets(in []upstream.ExpiryBucket) []pool.ExpiryBucket {
	if len(in) == 0 {
		return nil
	}
	out := make([]pool.ExpiryBucket, len(in))
	for i, b := range in {
		out[i] = pool.ExpiryBucket{Date: b.Date, ExpireAt: b.ExpireAt, Remain: b.Remain, Estimated: b.Estimated}
	}
	return out
}

// ---------------------------------------------------------------------------
// 只读接口
// ---------------------------------------------------------------------------

// overview 总览：池计数 + 每账号状态 + 面板元信息。
func (p *Panel) overview(w http.ResponseWriter, r *http.Request) {
	// 用 WithPaused 而不是 CountsDetailed：后者把暂停号并进 disabled（/status 的「不可用」
	// 口径），而面板概况卡片要分开展示（吸收上游 PR #130，issue #125）。
	total, healthy, cooling, disabled, paused, inFlightFull := p.cfg.Pool.CountsDetailedWithPaused()
	sticky := 0
	if p.cfg.StickyCount != nil {
		sticky = p.cfg.StickyCount()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"version":           p.cfg.Version,
		"poll_interval_sec": p.cfg.PollIntervalSec,
		"update":            p.updateSnapshot(),
		"uptime_sec":        int(time.Since(p.started).Seconds()),
		"auth_required":     p.apiKey() != "",
		"redis_mode":        p.cfg.RedisMode,
		"sticky_sessions":   sticky,
		"total":             total,
		"healthy":           healthy,
		"cooling":           cooling,
		"disabled":          disabled,
		"paused":            paused,
		"in_flight_full":    inFlightFull,
		// 模型降级路由表：前端据它标注「⤳ 已路由至 X」（限流的模型若配了等价模型）。
		"model_fallback": p.modelFallbackSnapshot(),
		"accounts":       p.cfg.Pool.List(),
		// 账号代理绑定摘要（uid → 节点名/地区/直连），替代内嵌全量 proxy_pool：
		// 每 5s 轮询不再随代理节点数膨胀；全量快照只在代理页/添加账号时按需拉。
		"account_proxy": p.accountProxyView(),
		// model_locks 模型级限流全清单（哪些模型不能用、锁了几个号、还要锁多久，移植上游
		// PR #120）：与 accounts 的账号池视图互补，前端「模型锁池」表直接渲染。无锁时为 null。
		"model_locks": p.cfg.Pool.ModelLockView(),
		// 到期提醒快照的节奏与年龄：界面轮询是 5 秒级，但卡片数据只随余额后台刷新
		// 更新（默认每 5 分钟）——把这两个数透出，前端才能如实标注「x 分钟前更新」。
		"balance_refresh_sec":  p.balanceRefreshSec(),
		"balance_refreshed_at": p.balanceRefreshedAt(),
		// 账号目录热重载（issue #199）：面板显示「上次重载时间/结果摘要」。
		"reload": p.reloadSnapshot(),
		// 今日救援次数（issue #273）：每条救援都要多打一次上游、重付整段 prompt。
		"rescue_today": p.rescueToday(),
	})
}

// rescueToday 今日各类救援次数；未接回调（或跨天归零后）为空对象。
func (p *Panel) rescueToday() map[string]int {
	if p.cfg.RescueToday == nil {
		return map[string]int{}
	}
	return p.cfg.RescueToday()
}

// reloadSnapshot 热重载状态（面板展示用）。无轮询时 interval_sec=0，前端据此
// 标注「仅手动」。
func (p *Panel) reloadSnapshot() map[string]any {
	at, res := p.ReloadStatus()
	p.reloadMu.Lock()
	interval := p.reloadInterval
	confirm := p.reloadDeleteConfirm
	p.reloadMu.Unlock()
	out := map[string]any{
		"interval_sec":   int(interval.Seconds()),
		"delete_confirm": confirm,
	}
	if !at.IsZero() {
		out["at"] = at
		out["added"] = res.Added
		out["updated"] = res.Updated
		out["removed"] = res.Removed
		out["parse_errors"] = res.ParseErrors
		out["skipped"] = res.Skipped
	}
	return out
}

// balanceRefreshSec 余额后台刷新间隔（秒）；无调度器/未开启时为 0。
func (p *Panel) balanceRefreshSec() int {
	if p.cfg.Scheduler == nil {
		return 0
	}
	return int(p.cfg.Scheduler.BalanceInterval() / time.Second)
}

// balanceRefreshedAt 最近一次后台余额刷新完成时刻；无调度器或尚未跑过为零值。
func (p *Panel) balanceRefreshedAt() time.Time {
	if p.cfg.Scheduler == nil {
		return time.Time{}
	}
	return p.cfg.Scheduler.BalanceRefreshedAt()
}

func (p *Panel) updateSnapshot() any {
	if p.cfg.Updater == nil {
		return nil
	}
	return p.cfg.Updater.Status()
}

// logsHandler 返回日志环形缓冲快照（时间升序，含频道标记 chat/task/sys）。
// archive_error：任务日志落盘故障（写失败不影响请求；前端可提示）。
//
// ?since=<RFC3339> 时只返回**该时刻之后**的条目（增量拉取）。面板「运行日志」页
// 每 5 秒拉一次全量（500 行，~90KB），绝大多数轮次这 500 行根本没变。
//
// 增量优先认 ?since_seq=<uint64>（只回 Seq 更大的条目）——这是**唯一可靠**的游标：
// TS 在同一时钟刻度内的多次写入完全相同（Windows 实测 ~15.6ms 粒度，一次 Write
// 的多行 + 背靠背的多次 Write 都会撞），按 TS 过滤必然要么重复、要么整批漏掉。
// 连「带纳秒的原始 TS 串」也救不了同一刻度内的多条。
//
// ?since 保留兼容（旧前端 / 手工 curl），语义仍是「TS 严格晚于 since」。
//
// 语义与全量一致：响应仍是 {entries, archive_error}，前端把新条目追加到已有列表。
// 游标过期时客户端自己做一次全量拉（环形缓冲淘汰最旧行时，被淘汰的行不会再来）。
func (p *Panel) logsHandler(w http.ResponseWriter, r *http.Request) {
	entries := p.logs.Snapshot()
	q := r.URL.Query()
	if raw := q.Get("since_seq"); raw != "" {
		if since, ok := parseSeqParam(raw); ok {
			filtered := entries[:0:0] // 新切片：不改 Snapshot 返回的底层数组
			for _, e := range entries {
				if e.Seq > since {
					filtered = append(filtered, e)
				}
			}
			entries = filtered
		}
	} else if raw := q.Get("since"); raw != "" {
		if since, ok := parseSinceParam(raw); ok {
			filtered := entries[:0:0] // 新切片：不改 Snapshot 返回的底层数组
			for _, e := range entries {
				if e.TS.After(since) {
					filtered = append(filtered, e)
				}
			}
			entries = filtered
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": entries, "archive_error": p.logs.ArchiveError()})
}

// parseSeqParam 解析 ?since_seq=。
//
// 非法值回落全量（与 parseSinceParam 同口径：宁可多给不可少给）。
// seq 初值是启动时刻的毫秒数（见 NewRing），远大于 0，故 since_seq=0 等价于
// 全量——正是首次加载想要的语义。
func parseSeqParam(raw string) (uint64, bool) {
	v, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// parseSinceParam 解析 ?since= 参数。
//
// 两种形态都要接受：
//   - 标准 RFC3339（带时区偏移，如 2026-10-25T08:59:32.05+08:00）；
//   - 偏移里的 "+" 被 URL 解码成空格（2026-...T08:59:32.05 08:00）——query
//     string 里的 "+" 会被解成空格，而 RFC3339 的正偏移恰好用 "+" 表示。
//
// 失败一律回落全量（宁可多给不可少给），不报错。
func parseSinceParam(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, true
	}
	// "+" 被解成空格的形态：把第一个空格还原成 "+" 再试。
	if i := strings.IndexByte(raw, ' '); i > 0 {
		fixed := raw[:i] + "+" + raw[i+1:]
		if t, err := time.Parse(time.RFC3339, fixed); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// 错误汇总的时间窗口选项（?window=）。
var errWindows = map[string]time.Duration{
	"1h":  time.Hour,
	"6h":  6 * time.Hour,
	"24h": 24 * time.Hour,
	"7d":  7 * 24 * time.Hour,
}

// errSummaryCacheTTL 聚合结果缓存时长：面板每 5 秒轮询一次，24h/7d 窗口每次重扫
// 落盘日志太浪费；缓存 30 秒，确认状态不在缓存里（响应时实时合并，点确认立刻生效）。
const errSummaryCacheTTL = 30 * time.Second

// errSummaryCache 一个窗口的聚合结果（不含确认状态）。
type errSummaryCache struct {
	at          time.Time
	from, to    time.Time
	rows        []ErrStat
	scanned     int
	source      string
	coveredFrom time.Time
	clamped     bool
	prevOK      bool
}

// errorSummary 把窗口内的 WARN/ERR 按「账号 × 类型 × 模型」聚合（见 errors.go），
// 同时给出按类型汇总（groups）与概览（totals）。
//
// 数据源：优先日志落盘（可覆盖 24h/7d，重启后仍在）；落盘未启用时退回内存环并标注
// source=ring。窗口默认 24h，支持 1h/6h/24h/7d。上一窗口数据不完整时不返回对比
// （prev_available=false）。
func (p *Panel) errorSummary(w http.ResponseWriter, r *http.Request) {
	label := r.URL.Query().Get("window")
	if label == "" {
		label = "24h"
	}
	win, ok := errWindows[label]
	if !ok {
		writeErr(w, http.StatusBadRequest, "window 只支持 1h / 6h / 24h / 7d")
		return
	}
	c := p.errSummaryCached(label, win)
	// 复制一份再合并确认状态：缓存里的 rows 是共享的，不能就地改。
	rows := make([]ErrStat, len(c.rows))
	copy(rows, c.rows)
	for i := range rows {
		rows[i].Acked = false
		rows[i].AckedAt = ""
		if at := p.errAcks.Get(rows[i].Key); at > 0 && rows[i].LastUnix > 0 && rows[i].LastUnix <= at {
			rows[i].Acked = true
			rows[i].AckedAt = formatErrTime(time.Unix(at, 0))
		}
	}
	coveredAt := ""
	if !c.coveredFrom.IsZero() {
		coveredAt = formatErrTime(c.coveredFrom)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"window":          label,
		"from":            c.from.Unix(),
		"to":              c.to.Unix(),
		"from_at":         formatErrTime(c.from),
		"to_at":           formatErrTime(c.to),
		"source":          c.source,
		"covered_from":    c.coveredFrom.Unix(),
		"covered_from_at": coveredAt,
		"clamped":         c.clamped,
		"prev_available":  c.prevOK,
		"scanned":         c.scanned,
		"updated_at":      c.at.In(cst.Loc).Format("15:04:05"),
		"rows":            rows,
		"groups":          GroupErrors(rows),
		"totals":          SumErrTotals(rows),
		"ack_error":       p.errAcks.Error(),
	})
}

// errSummaryCached 返回某窗口的聚合结果，30 秒内复用缓存。
func (p *Panel) errSummaryCached(label string, win time.Duration) *errSummaryCache {
	now := time.Now()
	p.errCacheMu.Lock()
	if c := p.errCache[label]; c != nil && now.Sub(c.at) < errSummaryCacheTTL {
		p.errCacheMu.Unlock()
		return c
	}
	p.errCacheMu.Unlock()

	from, to := now.Add(-win), now
	prevFrom, prevTo := from.Add(-win), from
	var lines []LogLine
	source, covered, scanned, truncated := p.logs.ScanRange(prevFrom, to, func(e LogEntry) {
		lines = append(lines, LogLine{Text: e.Text, TS: e.TS})
	})
	prevOK := !covered.IsZero() && !covered.After(prevFrom) && !truncated
	clamped := (!covered.IsZero() && covered.After(from)) || truncated
	rng := ErrRange{From: from, To: to}
	if prevOK {
		rng.PrevFrom, rng.PrevTo = prevFrom, prevTo
	}
	c := &errSummaryCache{
		at:          now,
		from:        from,
		to:          to,
		rows:        AggregateErrorsRange(lines, rng),
		scanned:     scanned,
		source:      source,
		coveredFrom: covered,
		clamped:     clamped,
		prevOK:      prevOK,
	}
	p.errCacheMu.Lock()
	p.errCache[label] = c
	p.errCacheMu.Unlock()
	return c
}

// errorAck 错误汇总「确认」：{"action":"ack"|"unack","keys":[...]}。
// 服务端用自己的时钟写确认时刻（不信任浏览器时钟）；keys 由 summary 响应下发。
func (p *Panel) errorAck(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string   `json:"action"`
		Keys   []string `json:"keys"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "请求体不是合法 JSON")
		return
	}
	if len(req.Keys) == 0 {
		writeErr(w, http.StatusBadRequest, "keys 不能为空")
		return
	}
	if len(req.Keys) > 5000 {
		writeErr(w, http.StatusBadRequest, "keys 过多")
		return
	}
	var err error
	switch req.Action {
	case "", "ack":
		err = p.errAcks.Ack(req.Keys, time.Now())
	case "unack":
		err = p.errAcks.Unack(req.Keys)
	default:
		writeErr(w, http.StatusBadRequest, "action 只支持 ack / unack")
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "保存确认状态失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "acked": p.errAcks.Count()})
}

// requestMetrics 返回进程内请求指标、最近 100 条与归档状态。
//
// ?recent=0 时**不返回** recent 数组（只回指标与归档状态）。面板「运行日志」页在
// 归档开启时用归档数据当请求记录表（request_logs），recent 数组用不上——但它有
// 100 条事件（~35KB），每 5 秒白拉一次、白解析一次、白 GC 一次。这里给前端一个
// 显式开关，让它按需索取。
func (p *Panel) requestMetrics(w http.ResponseWriter, r *http.Request) {
	if p.cfg.RequestLog == nil {
		writeErr(w, http.StatusNotImplemented, "request logger not available")
		return
	}
	// WB-21：显式 "0"/"false" 才跳过 recent——直接按需拷贝（limit=0 不拷贝环内事件）；
	// 缺省保持原行为（recent 全量），避免破坏既有调用方。
	limit := -1
	if v := r.URL.Query().Get("recent"); v == "0" || strings.EqualFold(v, "false") {
		limit = 0
	}
	snap := p.cfg.RequestLog.SnapshotLimit(limit)
	writeJSON(w, http.StatusOK, snap)
}

// requestLogs 从 JSONL 归档读取最近请求；limit 默认 200、最大 1000。
// 支持按 outcome/account/model/client_ip/user_agent 过滤（字符串字段为包含匹配）
// 与 from/to 时间区间（闭区间，unix 秒或 RFC3339）——面板「运行日志」的筛选框、
// 来源查询与「今天 / 自定义区间」都走这里。
func (p *Panel) requestLogs(w http.ResponseWriter, r *http.Request) {
	if p.cfg.RequestLog == nil {
		writeErr(w, http.StatusNotImplemented, "request logger not available")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	q := r.URL.Query()
	rows, err := p.cfg.RequestLog.ReadArchive(limit, reqlog.Filter{
		Outcome:   q.Get("outcome"),
		Account:   q.Get("account"),
		Model:     q.Get("model"),
		ClientIP:  q.Get("client_ip"),
		UserAgent: q.Get("user_agent"),
		Session:   q.Get("session"),
		From:      parseTimeParam(q.Get("from")),
		To:        parseTimeParam(q.Get("to")),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 空结果回 []（而不是 JSON null）：前端把 null 与"归档关闭"混在一起会走错分支，
	// 显示成不满足筛选条件的最近请求。
	if rows == nil {
		rows = []reqlog.Event{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": rows, "limit": limit})
}

// requestLogsClear 清空归档目录里的请求事件文件（面板「清空归档」）。
// 只删 requests-*.jsonl，与定期 prune 同口径；目录里的其它文件不碰。
// 删除由归档写循环执行（它是文件句柄的唯一持有者），所以这一步是串行的、不会把
// 正在写的文件删成「已删除但仍在写」。
func (p *Panel) requestLogsClear(w http.ResponseWriter, r *http.Request) {
	if p.cfg.RequestLog == nil {
		writeErr(w, http.StatusNotImplemented, "request logger not available")
		return
	}
	res, err := p.cfg.RequestLog.Purge()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	log.Printf("panel: 清空请求事件归档，删除 %d 个文件（%d 字节）", res.Files, res.Bytes)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "files": res.Files, "bytes": res.Bytes})
}

// creditHistory 返回积分变动流水（新的在前），供「运行日志 → 积分历史」展示。
// limit 默认 200、上限 1000（与 requestLogs 同口径）；可带 uid 精确过滤。
// 账号昵称在读取时用池快照填充——账本只存 uid，上游改名后旧流水也跟着更新，
// 且留痕路径不必碰 auth 的昵称锁。
func (p *Panel) creditHistory(w http.ResponseWriter, r *http.Request) {
	if p.cfg.CreditHistory == nil {
		writeErr(w, http.StatusNotImplemented, "credit history not available")
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	uid := r.URL.Query().Get("uid")
	nicks := p.nicknames()
	// 有 uid 过滤时必须先全量取回（账本上限默认 2000 条）：先截断再过滤会让
	// 筛选后的条数看起来像历史缺失。无过滤时只取 limit 条，不为一次展示拷贝整个账本。
	readLimit := limit
	if uid != "" {
		readLimit = 0
	}
	all := p.cfg.CreditHistory.Read(readLimit)
	out := make([]map[string]any, 0, limit)
	for _, e := range all {
		if uid != "" && e.UID != uid {
			continue
		}
		out = append(out, map[string]any{
			"time":    e.Time,
			"uid":     e.UID,
			"account": nicks[e.UID],
			"delta":   e.Delta,
			"before":  e.Before,
			"after":   e.After,
		})
		if len(out) >= limit {
			break
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": out, "limit": limit})
}

// nicknames 池内 uid → 昵称映射（仅展示用，不含任何凭证）。
func (p *Panel) nicknames() map[string]string {
	nicks := map[string]string{}
	if p.cfg.Pool == nil {
		return nicks
	}
	for _, s := range p.cfg.Pool.List() {
		if s.Nickname != "" {
			nicks[s.UID] = s.Nickname
		}
	}
	return nicks
}
