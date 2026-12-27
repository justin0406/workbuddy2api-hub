// batch.go 批量任务入口与手动批量单飞（签到/旅行/活跃/保活/余额）及昵称同步（WB-C-20 自 panel.go 拆出，逻辑未改）。
package panel

import (
	"log"
	"net/http"
	"sync"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// ---------------------------------------------------------------------------
// 批量任务
// ---------------------------------------------------------------------------

// tryStartBatch 手动全量运维接口的防重入闸门：五个动作（签到/旅行/活跃/保活/
// 余额）共用一把——它们都是逐号打上游，并发跑两轮 = 每号至少翻倍上游请求，正是
// 批间节流要避免的场景（与任务中心 tryLockAccount 的 409 语义一致）。
func (p *Panel) tryStartBatch(w http.ResponseWriter, action string) bool {
	if !p.batchRunning.CompareAndSwap(false, true) {
		writeErr(w, http.StatusConflict, "已有全量任务在执行中，请等待本轮完成后再触发")
		log.Printf("panel: %s 重复触发被拒绝（已有全量任务在跑）", action)
		return false
	}
	return true
}

// finishBatch 归还防重入闸门。
func (p *Panel) finishBatch() { p.batchRunning.Store(false) }

// checkinAll 手动触发全量签到（异步执行，进度看日志区/账号状态变化）。
func (p *Panel) checkinAll(w http.ResponseWriter, r *http.Request) {
	if !p.tryStartBatch(w, "全量签到") {
		return
	}
	if p.cfg.Scheduler == nil {
		p.finishBatch()
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	go func() {
		defer p.finishBatch()
		p.cfg.Scheduler.RunCheckinNowContext(p.baseContext())
	}()
	log.Printf("panel: 手动全量签到已触发（含猫猫旅行）")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
}

// travelAll 手动触发全量猫猫旅行巡检（异步执行）。
func (p *Panel) travelAll(w http.ResponseWriter, r *http.Request) {
	if !p.tryStartBatch(w, "全量旅行巡检") {
		return
	}
	if p.cfg.Scheduler == nil {
		p.finishBatch()
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	go func() {
		defer p.finishBatch()
		p.cfg.Scheduler.RunTravelNowContext(p.baseContext())
	}()
	log.Printf("panel: 手动全量旅行巡检已触发")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
}

// accountTravel POST /panel/api/accounts/{uid}/travel：单号推进一趟猫猫旅行（issue #227）。
// 与 checkin 同构——同步返回，外部调度器据此知道这一号本轮有没有动。门控在
// Scheduler.RunTravelNowFor 里（禁用/暂停/无 refresh token/global/企业一律跳过）。
func (p *Panel) accountTravel(w http.ResponseWriter, r *http.Request) {
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	uid := r.PathValue("uid")
	if p.cfg.Pool.AuthByUID(uid) == nil {
		writeErr(w, http.StatusNotFound, "account not found")
		return
	}
	ran := p.cfg.Scheduler.RunTravelNowFor(uid)
	if !ran {
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "ran": false, "skipped": true,
			"skip_reason": "禁用/暂停/无 refresh token/国际区/企业版账号不参与旅行",
		})
		return
	}
	log.Printf("panel: 按号旅行巡检 uid=%s 完成", uid)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ran": true})
}

// activityAll 手动触发全量活跃上报（异步执行；点亮连登 + 解锁领养前置）。
func (p *Panel) activityAll(w http.ResponseWriter, r *http.Request) {
	if !p.tryStartBatch(w, "全量活跃上报") {
		return
	}
	if p.cfg.Scheduler == nil {
		p.finishBatch()
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	go func() {
		defer p.finishBatch()
		p.cfg.Scheduler.RunActivityNowContext(p.baseContext())
	}()
	log.Printf("panel: 手动全量活跃上报已触发")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
}

// keepaliveAll 手动触发全量 token 保活（异步执行）。
func (p *Panel) keepaliveAll(w http.ResponseWriter, r *http.Request) {
	if !p.tryStartBatch(w, "全量保活") {
		return
	}
	if p.cfg.Scheduler == nil {
		p.finishBatch()
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	go func() {
		defer p.finishBatch()
		p.cfg.Scheduler.RunKeepaliveNowContext(p.baseContext())
	}()
	log.Printf("panel: 手动全量保活已触发")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "started": true})
}

// balanceAll 手动全量刷新余额：并发查上游、写回池内 credits（含解冻语义），
// 完成后返回——面板紧接着拉 overview 即是最新值。账号量小（个位数），
// 同步等待（上限受短 RPC 超时约束）比"触发后盲刷"体验更确定。
//
// 日志带调用来源：这条路径**只能**由面板 refresh 按钮触发，运维看到「没人点也刷新了」
// 时无从判断是谁打的（issue #249），把 RemoteAddr/UA 打出来即可区分浏览器误触、
// 开着旧标签页的机器、或持有面板 key 的脚本。
func (p *Panel) balanceAll(w http.ResponseWriter, r *http.Request) {
	if !p.tryStartBatch(w, "全量余额刷新") {
		return
	}
	defer p.finishBatch()
	if p.cfg.Scheduler == nil {
		writeErr(w, http.StatusNotImplemented, "scheduler not available")
		return
	}
	p.cfg.Scheduler.RunBalanceRefreshNowManualContext(r.Context())
	p.syncNicknames()
	log.Printf("panel: 手动全量余额刷新完成 src=%s ua=%q", r.RemoteAddr, r.UserAgent())
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "accounts": p.cfg.Pool.List()})
}

// syncNicknames 手动刷新时的昵称同步（issue #94 同步：上游改名免重登）。
// 只在面板手动「刷新」路径调用——后台余额定时器不触发（用户明确要求资料接口
// 仅手动触达）。逐号拉 /console/account，只取 nickname（手机号等敏感字段在
// upstream.FetchAccountProfile 内即被丢弃）；单号失败静默跳过，不打断余额刷新
// 的既有结果。
func (p *Panel) syncNicknames() {
	type job struct {
		uid string
		a   *auth.Auth
	}
	var jobs []job
	for _, st := range p.cfg.Pool.List() {
		if st.Disabled {
			continue
		}
		if a := p.cfg.Pool.AuthByUID(st.UID); a != nil && a.AccessTokenValue() != "" {
			jobs = append(jobs, job{uid: st.UID, a: a})
		}
	}
	if len(jobs) == 0 {
		return
	}
	var (
		mu      sync.Mutex
		updated int
		failed  int
		sem     = make(chan struct{}, 3)
		wg      sync.WaitGroup
	)
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			nick, err := p.cfg.Upstream.FetchAccountProfile(j.a)
			if err != nil {
				mu.Lock()
				failed++
				mu.Unlock()
				return
			}
			if p.cfg.Pool.SetNickname(j.uid, nick) {
				mu.Lock()
				updated++
				mu.Unlock()
			}
		}(j)
	}
	wg.Wait()
	if updated > 0 || failed > 0 {
		log.Printf("panel: 昵称同步：更新 %d 个，失败 %d 个（未变化不计数）", updated, failed)
	}
}
