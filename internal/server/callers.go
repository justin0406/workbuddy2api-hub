package server

import (
	"fmt"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/httpauth"
)

// 多调用方身份（M3）：一把全局密钥只能回答「是不是自己人」，回答不了「谁在刷」。
// 本文件给每个调用方一条独立的 key + 两条最常撞的限流（每分钟请求数、在途并发）。
//
// 刻意**不做**的三件事，都是为了让这一层保持可解释：
//   - 不做每 key 积分额度：那要给 settle 一路加 caller 归因 + 落盘 + 跨日清零，
//     与全局 budget 闸的语义还得先定谁先谁后。真要按调用方收费时再做，那时才有
//     真实口径可以对齐。
//   - 不做模型白名单：判定要读请求体里的 model，而 app 层中间件拿不到（也不该为了
//     鉴权去缓冲 body）。等真有人要「这个 key 只准用某几个模型」时，放在 handler 里
//     判定更诚实。
//   - 不做持久化：滑动窗口和在途数都是运行态，重启清零是正确语义（重启后没有在途）。

// CallerLimit 一个调用方的配置。RPM / MaxInFlight 为 0 表示该维度不限。
type CallerLimit struct {
	Name        string `json:"name"`
	Key         string `json:"key"`
	RPM         int    `json:"rpm"`
	MaxInFlight int    `json:"max_in_flight"`
}

// CallerStat 供 /status 读的运行态。
type CallerStat struct {
	Name        string `json:"name"`
	RPM         int    `json:"rpm"`
	RPMUsed     int    `json:"rpm_used"`
	MaxInFlight int    `json:"max_in_flight"`
	InFlight    int    `json:"in_flight"`
	Rejected    int64  `json:"rejected"`
}

type callerState struct {
	limit CallerLimit

	mu       sync.Mutex
	hits     []time.Time // 60s 滑窗内的放行时刻
	inFlight int
	rejected int64
}

// callerGates 全部调用方的闸。空表（未配置）时 identify 只回落到全局密钥，
// 与未加这一层前逐字相同。
type callerGates struct {
	mu    sync.RWMutex
	byKey map[string]string // key 原文 → name（配置里本来就是明文，与全局 api_key 同口径）
	by    map[string]*callerState
}

func newCallerGates(limits []CallerLimit) *callerGates {
	g := &callerGates{}
	g.replace(limits)
	return g
}

// replace 热重载。同名调用方**保留**滑动窗口与累计拒绝数——改个 RPM 不该把窗口清零，
// 否则运维每保存一次面板就等于给所有人放一次行。
func (g *callerGates) replace(limits []CallerLimit) {
	byKey := make(map[string]string, len(limits))
	by := make(map[string]*callerState, len(limits))
	g.mu.RLock()
	old := g.by
	g.mu.RUnlock()
	for _, l := range limits {
		if l.Name == "" {
			continue // 无名条目无法在 /status 里对上账，直接忽略
		}
		st := &callerState{}
		if prev, ok := old[l.Name]; ok && prev != nil {
			st.hits = prev.hits
			st.inFlight = prev.inFlight
			st.rejected = prev.rejected
		}
		st.limit = l
		by[l.Name] = st
		if l.Key != "" {
			byKey[l.Key] = l.Name
		}
	}
	g.mu.Lock()
	g.byKey = byKey
	g.by = by
	g.mu.Unlock()
}

// identify 用请求头里的 Bearer 认出调用方。
// 返回 ("", true) 表示「不是具名调用方」——调用方据此回落到全局密钥校验。
// 空表时永远返回这一支，因此未配置 callers 的部署行为完全不变。
func (g *callerGates) identify(r *http.Request) (name string, hit bool) {
	if g == nil {
		return "", false
	}
	g.mu.RLock()
	n := len(g.byKey)
	g.mu.RUnlock()
	if n == 0 {
		return "", false
	}
	tok, ok := httpauth.BearerToken(r)
	if !ok {
		return "", false
	}
	g.mu.RLock()
	name, hit = g.byKey[tok]
	g.mu.RUnlock()
	return name, hit
}

// admit 过限流并发一张放行凭证。release 必须调用（幂等），否则在途计数只增不减。
func (g *callerGates) admit(name string) (func(), error) {
	g.mu.RLock()
	st := g.by[name]
	g.mu.RUnlock()
	if st == nil {
		return func() {}, nil
	}
	now := time.Now()
	cut := now.Add(-callerRPMWindow)

	st.mu.Lock()
	// 滑窗裁剪：只留 60s 内的放行时刻。
	keep := st.hits[:0]
	for _, t := range st.hits {
		if t.After(cut) {
			keep = append(keep, t)
		}
	}
	st.hits = keep

	if st.limit.RPM > 0 && len(st.hits) >= st.limit.RPM {
		st.rejected++
		st.mu.Unlock()
		return nil, fmt.Errorf("%s 超过限流：每分钟 %d 次", st.limit.Name, st.limit.RPM)
	}
	if st.limit.MaxInFlight > 0 && st.inFlight >= st.limit.MaxInFlight {
		st.rejected++
		st.mu.Unlock()
		return nil, fmt.Errorf("%s 超过并发上限：%d 个在途", st.limit.Name, st.limit.MaxInFlight)
	}
	st.hits = append(st.hits, now)
	st.inFlight++
	st.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			st.mu.Lock()
			if st.inFlight > 0 {
				st.inFlight--
			}
			st.mu.Unlock()
		})
	}, nil
}

// stats 供 /status：按名字排序，避免每次刷新顺序抖动。
func (g *callerGates) stats() []CallerStat {
	if g == nil {
		return nil
	}
	g.mu.RLock()
	by := g.by
	names := make([]string, 0, len(by))
	for name := range by {
		names = append(names, name)
	}
	g.mu.RUnlock()
	sort.Strings(names)
	out := make([]CallerStat, 0, len(names))
	for _, name := range names {
		st := by[name]
		if st == nil {
			continue
		}
		st.mu.Lock()
		cut := time.Now().Add(-callerRPMWindow)
		used := 0
		for _, t := range st.hits {
			if t.After(cut) {
				used++
			}
		}
		cs := CallerStat{
			Name:        st.limit.Name,
			RPM:         st.limit.RPM,
			RPMUsed:     used,
			MaxInFlight: st.limit.MaxInFlight,
			InFlight:    st.inFlight,
			Rejected:    st.rejected,
		}
		st.mu.Unlock()
		out = append(out, cs)
	}
	return out
}

const callerRPMWindow = time.Minute
