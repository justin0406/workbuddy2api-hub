package panel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

type taskJobServerState struct {
	mu         sync.Mutex
	calls      int
	firstOnce  sync.Once
	firstCall  chan struct{}
	release    chan struct{}
	releaseOne sync.Once
	tasksJSON  string
	blockMP    bool
}

func newTaskJobTestPanel(t *testing.T, uid string, realm string, serverState *taskJobServerState) (*Panel, context.CancelFunc, string) {
	t.Helper()
	if serverState == nil {
		serverState = &taskJobServerState{firstCall: make(chan struct{}), release: make(chan struct{})}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serverState.mu.Lock()
		serverState.calls++
		serverState.mu.Unlock()
		if r.URL.Path == "/v2/activity/growth/tasks" && r.Method == http.MethodGet {
			if serverState.blockMP && r.Header.Get("X-Client-Platform") != "miniprogram" {
				_, _ = fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"tasks":[]}}`)
				return
			}
			serverState.firstOnce.Do(func() { close(serverState.firstCall) })
			<-serverState.release // Deliberately ignore request cancellation to exercise app shutdown joining.
			w.Header().Set("Content-Type", "application/json")
			tasks := serverState.tasksJSON
			if tasks == "" {
				tasks = "[]"
			}
			_, _ = fmt.Fprintf(w, `{"code":0,"msg":"OK","data":{"tasks":%s}}`, tasks)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(func() {
		serverState.open()
		server.Close()
	})

	account := &auth.Auth{UID: uid, Nickname: "task job test", AccessToken: "token"}
	if realm == "global" {
		if _, err := auth.BackfillRealmFor(account, "global"); err != nil {
			t.Fatal(err)
		}
	}
	accounts := pool.New("")
	accounts.Add(account)
	client := upstream.New()
	client.HTTP = &http.Client{Timeout: 5 * time.Second}
	client.ChatBaseCN, client.BillingBaseCN, client.WebBaseCN = server.URL, server.URL, server.URL
	p := New(Config{
		Pool:             accounts,
		Upstream:         client,
		AutoTasksEnabled: func() bool { return true },
	})
	appCtx, cancel := context.WithCancel(context.Background())
	path := filepath.Join(t.TempDir(), "task-jobs.json")
	if err := p.StartTaskJobs(appCtx, path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		// 先放行假上游里被刻意阻塞的请求再等 StopTaskJobs：否则停机 join 要等
		// 客户端 HTTP 超时（5s）——每个用例白白慢 5s。
		serverState.open()
		p.StopTaskJobs()
	})
	return p, cancel, path
}

func (s *taskJobServerState) open() {
	if s == nil {
		return
	}
	s.releaseOne.Do(func() { close(s.release) })
}

func (s *taskJobServerState) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func waitTaskJobRequest(t *testing.T, s *taskJobServerState) {
	t.Helper()
	select {
	case <-s.firstCall:
	case <-time.After(3 * time.Second):
		t.Fatal("background task did not make its first upstream request")
	}
}

func TestAccountTaskAutoAllRespondsImmediatelyAndIgnoresDisconnect(t *testing.T) {
	state := &taskJobServerState{firstCall: make(chan struct{}), release: make(chan struct{})}
	p, cancelApp, _ := newTaskJobTestPanel(t, "task-job-disconnect", "cn", state)
	requestCtx, disconnect := context.WithCancel(context.Background())
	r := newLoopbackRequest(http.MethodPost, "/panel/api/accounts/task-job-disconnect/tasks/auto_all", nil).WithContext(requestCtx)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	var response struct {
		OK      bool    `json:"ok"`
		Started bool    `json:"started"`
		Job     TaskJob `json:"job"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if !response.OK || !response.Started || response.Job.UID != "task-job-disconnect" {
		t.Fatalf("unexpected immediate response: %+v", response)
	}
	waitTaskJobRequest(t, state)
	disconnect()

	duplicate, started, err := p.StartAccountTaskJob(response.Job.UID, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if started || duplicate.ID != response.Job.ID {
		t.Fatalf("duplicate start = started %v, job id %q; want false and %q", started, duplicate.ID, response.Job.ID)
	}
	if job, ok := p.GetTaskJob(response.Job.UID); !ok || job.ID != response.Job.ID || job.Status != "running" {
		t.Fatalf("request disconnect canceled the job: ok=%v job=%+v", ok, job)
	}

	cancelApp()
	stopped := make(chan struct{})
	go func() {
		p.StopTaskJobs()
		close(stopped)
	}()
	state.open()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopTaskJobs did not wait for the in-flight upstream call")
	}
	if got := state.count(); got != 1 {
		t.Fatalf("upstream calls after cancellation = %d, want only the in-flight request", got)
	}
	job, ok := p.GetTaskJob(response.Job.UID)
	if !ok || job.Status != "interrupted" {
		t.Fatalf("stopped job = %+v, want interrupted", job)
	}
}

func TestStartAccountTaskJobSharesExistingAccountLock(t *testing.T) {
	p, _, _ := newTaskJobTestPanel(t, "task-job-lock", "cn", nil)
	if !p.tryLockAccount("task-job-lock") {
		t.Fatal("could not take test account lock")
	}
	_, _, err := p.StartAccountTaskJob("task-job-lock", "manual")
	p.unlockAccount("task-job-lock")
	if !errors.Is(err, errTaskJobBusy) {
		t.Fatalf("start with existing task lock error = %v, want errTaskJobBusy", err)
	}
}

func TestStartGlobalTaskJobDoesNotCallUpstream(t *testing.T) {
	state := &taskJobServerState{firstCall: make(chan struct{}), release: make(chan struct{})}
	p, _, _ := newTaskJobTestPanel(t, "task-job-global", "global", state)
	w := httptest.NewRecorder()
	r := newLoopbackRequest(http.MethodPost, "/panel/api/accounts/task-job-global/tasks/auto_all", nil)
	p.ServeHTTP(w, r)
	if w.Code != http.StatusNotImplemented {
		t.Fatalf("status = %d, want 501; body=%s", w.Code, w.Body.String())
	}
	if got := state.count(); got != 0 {
		t.Fatalf("global task endpoint made %d upstream requests, want 0", got)
	}
	if _, _, err := p.StartAccountTaskJob("task-job-global", "daily"); !errors.Is(err, errTaskJobGlobal) {
		t.Fatalf("global start error = %v, want errTaskJobGlobal", err)
	}
	p.StartNewAccountTasks("task-job-global") // Automatic global accounts are silently ignored.
	if jobs := p.ListTaskJobs(); len(jobs) != 0 {
		t.Fatalf("global auto-start created jobs: %+v", jobs)
	}
	if got := state.count(); got != 0 {
		t.Fatalf("global job start made %d upstream requests, want 0", got)
	}
}

func TestPendingTaskJobStopsIfAccountBecomesDisabled(t *testing.T) {
	state := &taskJobServerState{firstCall: make(chan struct{}), release: make(chan struct{})}
	p, _, _ := newTaskJobTestPanel(t, "task-job-disabled", "cn", state)
	m := p.getTaskJobManager()
	m.sem <- struct{}{}
	m.sem <- struct{}{}
	job, started, err := p.StartAccountTaskJob("task-job-disabled", "manual")
	if err != nil || !started {
		t.Fatalf("start = started %v, err %v", started, err)
	}
	p.cfg.Pool.Disable(job.UID, "test disabled")
	<-m.sem // Let the job leave pending and perform its local eligibility check.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		current, _ := p.GetTaskJob(job.UID)
		if current.Status == "error" {
			if got := state.count(); got != 0 {
				t.Fatalf("disabled pending job made %d upstream requests", got)
			}
			<-m.sem
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("pending job did not stop after account was disabled")
}

func TestTaskJobsRecoverInterruptedWorkAndStopBetweenRequests(t *testing.T) {
	state := &taskJobServerState{firstCall: make(chan struct{}), release: make(chan struct{})}
	p, cancelApp, path := newTaskJobTestPanel(t, "task-job-resume", "cn", state)
	now := time.Now().UTC()
	job := TaskJob{
		ID:        "persisted-job-id",
		UID:       "task-job-resume",
		Nickname:  "saved name",
		Realm:     "cn",
		Trigger:   "manual",
		Status:    "running",
		StartedAt: now.Add(-time.Minute),
		UpdatedAt: now.Add(-time.Second),
		Total:     len(autoActions),
		Completed: 1,
		Results:   []map[string]any{{"task_code": "chat_5", "status": "done", "message": "已领取"}},
	}
	// Recreate the panel/manager so StartTaskJobs exercises disk recovery.
	p.StopTaskJobs()
	cancelApp()
	raw, err := json.Marshal(taskJobFile{Version: 1, Jobs: []TaskJob{job}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	accounts := pool.New("")
	accounts.Add(&auth.Auth{UID: job.UID, Nickname: job.Nickname, AccessToken: "token"})
	client := upstream.New()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		state.mu.Lock()
		state.calls++
		state.mu.Unlock()
		if r.URL.Path == "/v2/activity/growth/tasks" && r.Method == http.MethodGet {
			state.firstOnce.Do(func() { close(state.firstCall) })
			<-state.release
			_, _ = fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"tasks":[]}}`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(func() { state.open(); server.Close() })
	client.HTTP = &http.Client{Timeout: 5 * time.Second}
	client.ChatBaseCN, client.BillingBaseCN, client.WebBaseCN = server.URL, server.URL, server.URL
	restarted := New(Config{Pool: accounts, Upstream: client, AutoTasksEnabled: func() bool { return true }})
	appCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); restarted.StopTaskJobs() })
	if err := restarted.StartTaskJobs(appCtx, path); err != nil {
		t.Fatal(err)
	}
	recovered, ok := restarted.GetTaskJob(job.UID)
	if !ok || recovered.Status != "interrupted" {
		t.Fatalf("recovered job = %+v, want interrupted", recovered)
	}
	if len(recovered.Results) != 1 || recovered.Results[0]["task_code"] != "chat_5" {
		t.Fatalf("recovered result snapshot = %#v, want persisted chat_5 result", recovered.Results)
	}
	// Returned snapshots own their result maps and cannot mutate manager state.
	recovered.Results[0]["status"] = "corrupted"
	again, _ := restarted.GetTaskJob(job.UID)
	if again.Results[0]["status"] != "done" {
		t.Fatalf("mutating returned job changed stored result: %#v", again.Results[0])
	}

	restarted.ResumeTaskJobs()
	waitTaskJobRequest(t, state)
	running, ok := restarted.GetTaskJob(job.UID)
	if !ok || running.ID != job.ID || (running.Status != "running" && running.Status != "pending") {
		t.Fatalf("resumed job = %+v, want same job running or queued", running)
	}
	cancel()
	stopped := make(chan struct{})
	go func() { restarted.StopTaskJobs(); close(stopped) }()
	state.open()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("StopTaskJobs did not finish after the in-flight request returned")
	}
	if got := state.count(); got != 1 {
		t.Fatalf("upstream calls after cancellation = %d, want only the in-flight request", got)
	}
	finished, ok := restarted.GetTaskJob(job.UID)
	if !ok || finished.Status != "interrupted" {
		t.Fatalf("job after stop = %+v, want interrupted", finished)
	}
}

func TestResumedJobDoesNotClaimPreviouslyClaimedTask(t *testing.T) {
	const uid = "task-job-no-repeat-claim"
	var mu sync.Mutex
	claimCalls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v2/activity/growth/tasks" && r.Method == http.MethodGet {
			_, _ = fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"tasks":[{"task_code":"chat_5","target":5,"current":5,"accept_status":"claimed"}]}}`)
			return
		}
		if r.Method == http.MethodPost && (r.URL.Path == "/v2/activity/growth/tasks/reward/claim" || len(r.URL.Path) > len("/claim") && r.URL.Path[len(r.URL.Path)-len("/claim"):] == "/claim") {
			mu.Lock()
			claimCalls++
			mu.Unlock()
			_, _ = fmt.Fprint(w, `{"code":0,"msg":"OK","data":{"credit":100,"energy":0}}`)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	accounts := pool.New("")
	accounts.Add(&auth.Auth{UID: uid, AccessToken: "token"})
	client := upstream.New()
	client.HTTP = &http.Client{Timeout: 5 * time.Second}
	client.ChatBaseCN, client.BillingBaseCN, client.WebBaseCN = server.URL, server.URL, server.URL
	p := New(Config{Pool: accounts, Upstream: client, AutoTasksEnabled: func() bool { return true }})
	path := filepath.Join(t.TempDir(), "task-jobs.json")
	now := time.Now().UTC()
	raw, err := json.Marshal(taskJobFile{Version: 1, Jobs: []TaskJob{{
		ID: "resume-no-claim", UID: uid, Realm: "cn", Trigger: "manual", Status: "running",
		StartedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-time.Second), Total: len(autoActions),
		Completed: 1, Results: []map[string]any{{"task_code": "chat_5", "status": "done"}},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); p.StopTaskJobs() })
	if err := p.StartTaskJobs(ctx, path); err != nil {
		t.Fatal(err)
	}
	p.ResumeTaskJobs()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		job, ok := p.GetTaskJob(uid)
		if ok && job.Status == "finished" {
			if len(job.Results) == 0 || job.Results[0]["task_code"] != "chat_5" {
				t.Fatalf("finished results lost the already-claimed task: %#v", job.Results)
			}
			mu.Lock()
			gotClaims := claimCalls
			mu.Unlock()
			if gotClaims != 0 {
				t.Fatalf("resumed run issued %d claims for an already-claimed task", gotClaims)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	job, _ := p.GetTaskJob(uid)
	t.Fatalf("resumed job did not finish: %+v", job)
}

func TestTaskJobStatusReturnsNullForExistingAccountWithoutJob(t *testing.T) {
	p, _, _ := newTaskJobTestPanel(t, "task-job-empty", "cn", nil)
	r := newLoopbackRequest(http.MethodGet, "/panel/api/accounts/task-job-empty/tasks/job", nil)
	w := httptest.NewRecorder()
	r.SetPathValue("uid", "task-job-empty")
	p.taskJobStatus(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var response struct {
		Job json.RawMessage `json:"job"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if string(response.Job) != "null" {
		t.Fatalf("job = %s, want null", response.Job)
	}
}

func TestCloneTaskJobCopiesNonEmptyResults(t *testing.T) {
	original := TaskJob{Results: []map[string]any{{"task_code": "chat_5", "status": "done"}}}
	clone := cloneTaskJob(original)
	if len(clone.Results) != 1 || clone.Results[0]["task_code"] != "chat_5" || clone.Results[0]["status"] != "done" {
		t.Fatalf("clone results = %#v, want preserved task result", clone.Results)
	}
	clone.Results[0]["status"] = "changed"
	if original.Results[0]["status"] != "done" {
		t.Fatalf("clone shares result map with original: %#v", original.Results[0])
	}
}

// TestTaskJobsPersistenceDebounced 锁外防抖落盘：一轮 50 个事件只触发 1–2 次写盘，
// 且最终文件包含全部结果（不因合并丢状态）。
func TestTaskJobsPersistenceDebounced(t *testing.T) {
	p, _, path := newTaskJobTestPanel(t, "task-job-debounce", "cn", nil)
	m := p.getTaskJobManager()
	if m == nil {
		t.Fatal("task job manager not started")
	}
	m.mu.Lock()
	m.persistDelay = 40 * time.Millisecond
	now := time.Now().UTC()
	m.jobs["task-job-debounce"] = TaskJob{
		ID: "debounce-job", UID: "task-job-debounce", Nickname: "n", Realm: "cn", Trigger: "manual",
		Status: "running", StartedAt: now, UpdatedAt: now, Total: 50, Results: []map[string]any{},
	}
	m.mu.Unlock()
	for i := 0; i < 50; i++ {
		code := fmt.Sprintf("task_%02d", i)
		m.observe("task-job-debounce", "debounce-job", autoTaskRunEvent{
			Kind: "result", TaskCode: code,
			Result: map[string]any{"task_code": code, "status": "done", "title": code},
		})
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.Lock()
		writes := m.writeCount
		m.mu.Unlock()
		if writes > 0 {
			// 等防抖窗口结束（若还有尾部落盘）再校验收敛。
			time.Sleep(150 * time.Millisecond)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	m.mu.Lock()
	writes := m.writeCount
	m.mu.Unlock()
	if writes < 1 || writes > 2 {
		t.Fatalf("50 个事件落盘次数 = %d，期望 1–2 次（防抖合并）", writes)
	}
	saved, err := readTaskJobs(path)
	if err != nil {
		t.Fatal(err)
	}
	job, ok := saved["task-job-debounce"]
	if !ok || len(job.Results) != 50 {
		t.Fatalf("落盘结果 = %d 条（ok=%v），期望 50 条全部保留", len(job.Results), ok)
	}
}

// TestTaskJobsSummaryTrimsResults tasks/jobs?summary=1 每个作业只回最近 3 条结果，
// 完整列表（无 summary）保持全部结果；单号详情走 tasks/job。
func TestTaskJobsSummaryTrimsResults(t *testing.T) {
	p, _, _ := newTaskJobTestPanel(t, "task-job-summary", "cn", nil)
	m := p.getTaskJobManager()
	now := time.Now().UTC()
	results := make([]map[string]any, 0, 6)
	for i := 0; i < 6; i++ {
		results = append(results, map[string]any{"task_code": fmt.Sprintf("c%d", i), "status": "done"})
	}
	m.mu.Lock()
	m.jobs["task-job-summary"] = TaskJob{
		ID: "summary-job", UID: "task-job-summary", Nickname: "n", Realm: "cn", Trigger: "manual",
		Status: "finished", StartedAt: now, UpdatedAt: now, Total: 6, Completed: 6, Results: results,
	}
	m.mu.Unlock()

	fetch := func(query string) []TaskJob {
		w := httptest.NewRecorder()
		r := newLoopbackRequest(http.MethodGet, "/panel/api/tasks/jobs"+query, nil)
		p.taskJobsHandler(w, r)
		var resp struct {
			OK   bool      `json:"ok"`
			Jobs []TaskJob `json:"jobs"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		return resp.Jobs
	}
	full := fetch("")
	if len(full) != 1 || len(full[0].Results) != 6 {
		t.Fatalf("全量列表 results=%d，期望 6", len(full[0].Results))
	}
	sum := fetch("?summary=1")
	if len(sum) != 1 || len(sum[0].Results) != taskJobSummaryResults {
		t.Fatalf("summary results=%d，期望 %d", len(sum[0].Results), taskJobSummaryResults)
	}
	if got := sum[0].Results[0]["task_code"]; got != "c3" {
		t.Fatalf("summary 应保留最近 3 条（从 c3 起），实际首条 %v", got)
	}
}
