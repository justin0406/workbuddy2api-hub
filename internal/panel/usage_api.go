// usage_api.go 用量/积分构成/余额趋势接口与 JSON 响应 helper（WB-C-20 自 panel.go 拆出，逻辑未改）。
package panel

import (
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
	"github.com/justin0406/workbuddy2api-hub/internal/usage"
)

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

// usage 返回逐请求用量聚合。统计窗口三选一：
//   - from/to（unix 秒）：显式区间，用于「今天」与「自定义」——区间由浏览器按
//     本地时区算好再发，服务端时区与浏览器不一致时「今天」才不会被算错；
//   - hours：滚动窗口（默认 72，上限 1440=60 天），卡片汇总/按域/按账号/按模型/
//     时序**全部**按该窗口统计；显式 hours=0 表示全部历史（含 90 天前折叠出的日桶）；
//   - 都不给：等同于 hours=72（保持旧调用方行为）。
func (p *Panel) usage(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	q := r.URL.Query()
	win := usage.Window{}
	win.From = parseTimeParam(q.Get("from"))
	win.To = parseTimeParam(q.Get("to"))
	if win.From.IsZero() && win.To.IsZero() {
		win.Hours = 72
		if v := q.Get("hours"); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n >= 0 {
				win.Hours = n
			}
		}
		if win.Hours > 1440 {
			win.Hours = 1440
		}
	}
	// 昵称仅用于展示，取自池快照（不含任何凭证）。
	nicks := p.nicknames()
	var currentRate func(realm, model string) string
	if p.cfg.Upstream != nil {
		currentRate = p.cfg.Upstream.ModelRate
	}
	writeJSON(w, http.StatusOK, p.cfg.Usage.SnapshotWindow(win, nicks, currentRate))
}

// parseTimeParam 解析时间查询参数：unix 秒（前端默认）或 RFC3339（便于手工调
// 接口/写脚本）。空串与非法值都返回零值 = 该侧不设界，不报错——区间参数是可选
// 增强，拼错一个 from 不该让整页用量打不开。
func parseTimeParam(v string) time.Time {
	v = strings.TrimSpace(v)
	if v == "" {
		return time.Time{}
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n <= 0 {
			return time.Time{}
		}
		// 兼容秒与毫秒（前端可能直接把 Date.now() 传上来）。
		if n > 1e12 {
			return time.UnixMilli(n)
		}
		return time.Unix(n, 0)
	}
	if t, err := time.Parse(time.RFC3339, v); err == nil {
		return t
	}
	if t, err := time.ParseInLocation("2006-01-02T15:04", v, time.Local); err == nil {
		return t
	}
	return time.Time{}
}

// usageSave 立即把内存中的用量桶落盘（正常由后台 30s 防抖刷新负责）。
func (p *Panel) usageSave(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Usage == nil {
		writeErr(w, http.StatusNotImplemented, "usage recorder not available")
		return
	}
	p.cfg.Usage.Save()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// packages 返回全部启用账号的积分包构成，供「积分构成」视图对比。
// 已禁用账号不再请求上游（也不携带 X-Device-Token 消耗配额，参考上游 PR #463 / #461）。
//
// 逐个账号向上游查（并发有上限，避免瞬时打满上游限流），失败只在对应账号上
// 标 error，不影响其它账号——一个号 token 失效不该让整页空白。
func (p *Panel) packages(w http.ResponseWriter, r *http.Request) {
	all := p.cfg.Pool.List()
	accts := make([]pool.Status, 0, len(all))
	for _, s := range all {
		if s.Disabled {
			continue
		}
		accts = append(accts, s)
	}
	type row struct {
		UID      string                   `json:"uid"`
		Nickname string                   `json:"nickname"`
		Realm    string                   `json:"realm"`
		Remain   int64                    `json:"remain"`
		Size     int64                    `json:"size"`
		Packages []upstream.CreditPackage `json:"packages"`
		// Plan/PlanEvidence 账号套餐分类（见 pool.ClassifyPlan）：包名派生，无包时 unknown。
		Plan         pool.PlanKind `json:"plan"`
		PlanEvidence string        `json:"plan_evidence,omitempty"`
		Error        string        `json:"error,omitempty"`
	}
	out := make([]row, len(accts))

	sem := make(chan struct{}, 3)
	var wg sync.WaitGroup
	for i, s := range accts {
		wg.Add(1)
		go func(i int, s pool.Status) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			it := row{UID: s.UID, Nickname: s.Nickname, Realm: s.Realm}
			a := p.cfg.Pool.AuthByUID(s.UID)
			if a == nil {
				it.Error = "account not loaded"
				out[i] = it
				return
			}
			packs, remain, size, err := p.cfg.Upstream.CreditPackages(a)
			if err != nil {
				it.Error = err.Error()
				out[i] = it
				return
			}
			// CN 个人号：顺手把上游权威包分布写回池内到期桶（issue #450）。零额外上游
			// 请求；企业/静态 Key/国际版走别的额度路径，不写回（避免把它们的桶清空）。
			if !a.UsesEnterpriseBilling() && !a.IsGlobal() {
				p.cfg.Pool.SetExpiryBuckets(s.UID, poolExpiryBuckets(upstream.ExpiryBucketsFromPackages(packs, time.Now())))
			}
			it.Packages = packs
			it.Remain = remain
			it.Size = size
			names := make([]string, 0, len(packs))
			for _, pk := range packs {
				names = append(names, pk.Name)
			}
			it.Plan, it.PlanEvidence = pool.ClassifyPlan(names)
			out[i] = it
		}(i, s)
	}
	wg.Wait()

	// 余额降序：多的在前，便于和少的对比。
	sort.SliceStable(out, func(i, j int) bool { return out[i].Remain > out[j].Remain })
	writeJSON(w, http.StatusOK, map[string]any{"accounts": out})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	raw, err := json.Marshal(v)
	if err != nil {
		// 序列化失败绝不能仍回 200 空 body（前端 .json().catch(()=>({})) 会当零值渲染）：
		// 明确 500 + 错误 JSON，并留下日志便于定位不可序列化的值（chan/func/NaN 等）。
		log.Printf("panel: writeJSON marshal failed: %v", err)
		status = http.StatusInternalServerError
		raw = []byte(`{"ok":false,"error":"internal json encode error"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(raw)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "error": msg})
}

// balanceHistory 返回余额采样序列，供「余额趋势」视图画折线。
// days 查询参数控制窗口（默认 30，上限 30 = detailedKeep；更早的数据已折叠为日粒度，
// 传更大值也只能拿到日粒度点）。
func (p *Panel) balanceHistory(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Balance == nil {
		writeErr(w, http.StatusNotImplemented, "balance recorder not available")
		return
	}
	days := 30
	if v := r.URL.Query().Get("days"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			days = n
		}
	}
	if days > 30 {
		days = 30
	}
	since := time.Now().AddDate(0, 0, -days)
	// 昵称仅用于展示，取自池快照（不含任何凭证）；实时值优先，历史值兜底。
	// 昵称与域仅用于展示，取自池快照（不含任何凭证）；实时值优先，历史值兜底。
	// realm 必须在 Snapshot 前注入：cn 与 global 的积分不同源、不可互换，
	// 跨域求和语义不成立，前端需按域分组渲染。
	for _, st := range p.cfg.Pool.List() {
		if st.Nickname != "" {
			p.cfg.Balance.SetName(st.UID, st.Nickname)
		}
		if st.Realm != "" {
			p.cfg.Balance.SetRealm(st.UID, st.Realm)
		}
	}
	series, now := p.cfg.Balance.Snapshot(since)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"now":    now.Format(time.RFC3339),
		"days":   days,
		"series": series,
	})
}
