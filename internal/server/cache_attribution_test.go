// cache_attribution_test.go 钉住「缓存未命中按对话归因」的判据与文案。
//
// 背景：cacheMissWarn 原来只有模型维度（everHit 按模型记一个 bool），把换号、
// 换会话、客户端压缩历史、换模型这四种**预期内**的整段未命中一起报成 WARN，
// 事件日志被噪音淹没。这里逐条钉住 noteAt 的判定顺序：任一命中降级 INFO 并写明
// 原因，全都不命中才 WARN；同时钉住 INFO/WARN 的独立节流与会话状态的淘汰上限。
package server

import (
	"bytes"
	"log"
	"strconv"
	"strings"
	"testing"
	"time"
)

// withCacheLog 接管标准 logger 的输出（cacheMissWarn 走 log.Printf）。
//
// 本文件刻意不用 t.Parallel：log 的输出目标是进程级全局的，并行用例会互相串行
// 不了断言（包内其它并行用例只在顺序用例全部结束后才恢复，不会与本文件重叠）。
func withCacheLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return &buf
}

// cacheObsHit 一个「上一轮命中过」的会话：模型 glm-5.3、账号 acct-1、
// 会话 conv-A、12 条消息、9000 输入 token。
func cacheObsHit() cacheObs {
	return cacheObs{
		Model: "glm-5.3", UID: "sess-A", Acct: "acct-1", ConvID: "conv-A",
		Msgs: 12, Prompt: 9000, Hit: 8000, Miss: 1000,
	}
}

// cacheObsMiss 把同一会话的观测改成「本轮整段未命中」（hit=0、miss=prompt）。
func cacheObsMiss(prev cacheObs) cacheObs {
	prev.Hit, prev.Miss = 0, prev.Prompt
	return prev
}

// cacheLogLines 取出日志行，并剥掉标准 logger 默认的 "2026/12/11 07:28:50 " 前缀，
// 好让断言直接从级别开始比（日期时间由 log 包的 LstdFlags 加，不受用例控制）。
func cacheLogLines(buf *bytes.Buffer) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		for _, lv := range []string{"WARN: ", "INFO: "} {
			if i := strings.Index(l, lv); i > 0 {
				l = l[i:]
				break
			}
		}
		out = append(out, l)
	}
	return out
}

// hasWarn 判断这批日志里有没有 WARN 行。
func hasWarn(lines []string) bool {
	for _, l := range lines {
		if strings.HasPrefix(l, "WARN: ") {
			return true
		}
	}
	return false
}

// TestCacheMissAttributionBranches 覆盖六个分支。每个子用例用独立信号对象 + 假时钟，
// 单独删掉任一分支都会让它对应的子用例红（见任务回报里的变异实测）。
func TestCacheMissAttributionBranches(t *testing.T) {
	base := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		prev  cacheObs
		cur   cacheObs
		level string
		want  []string
	}{
		{
			name:  "1-换模型",
			prev:  cacheObsHit(),
			cur:   func() cacheObs { o := cacheObsMiss(cacheObsHit()); o.Model = "glm-5.4"; return o }(),
			level: "INFO",
			want:  []string{"换了模型（glm-5.3 → glm-5.4）", "属预期"},
		},
		{
			name:  "2-换账号",
			prev:  cacheObsHit(),
			cur:   func() cacheObs { o := cacheObsMiss(cacheObsHit()); o.Acct = "acct-2"; return o }(),
			level: "INFO",
			want:  []string{"换了账号（acct-1 → acct-2）", "上游前缀缓存按账号隔离", "属预期"},
		},
		{
			name:  "3-换会话",
			prev:  cacheObsHit(),
			cur:   func() cacheObs { o := cacheObsMiss(cacheObsHit()); o.ConvID = "conv-B"; return o }(),
			level: "INFO",
			want:  []string{"会话 id 变了（conv-A → conv-B）", "属预期"},
		},
		{
			name:  "4-输入 token 变少",
			prev:  cacheObsHit(),
			cur:   func() cacheObs { o := cacheObsMiss(cacheObsHit()); o.Prompt, o.Miss = 8200, 8200; return o }(),
			level: "INFO",
			want:  []string{"输入 token 比上一轮少（9000 → 8200）", "客户端压缩或改写了历史", "属预期"},
		},
		{
			name:  "5-消息条数变少",
			prev:  cacheObsHit(),
			cur:   func() cacheObs { o := cacheObsMiss(cacheObsHit()); o.Msgs = 9; return o }(),
			level: "INFO",
			want:  []string{"消息条数比上一轮少（12 → 9）", "客户端压缩或改写了历史", "属预期"},
		},
		{
			name:  "6-全都没变",
			prev:  cacheObsHit(),
			cur:   cacheObsMiss(cacheObsHit()),
			level: "WARN",
			want:  []string{"同一会话大前缀整段未命中", "距上一轮 3.0s", "prompt=9000", "miss=9000"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := withCacheLog(t)
			c := newCacheMissSignal()
			c.noteAt(base, tc.prev)
			c.noteAt(base.Add(3*time.Second), tc.cur)

			lines := cacheLogLines(buf)
			if len(lines) != 1 {
				t.Fatalf("日志行数=%d，want 1（lines=%v）", len(lines), lines)
			}
			if !strings.HasPrefix(lines[0], tc.level+": [server] cache miss:") {
				t.Fatalf("级别不对：%s", lines[0])
			}
			for _, w := range tc.want {
				if !strings.Contains(lines[0], w) {
					t.Fatalf("文案缺 %q：%s", w, lines[0])
				}
			}
		})
	}
}

// TestCacheMissFirstObservationSilent 会话的第一轮观测没有对照，不该打任何日志
// （新会话天然全 miss，旧实现在这一轮只记 everHit、不报）。
func TestCacheMissFirstObservationSilent(t *testing.T) {
	buf := withCacheLog(t)
	c := newCacheMissSignal()
	c.noteAt(time.Unix(1000, 0), cacheObsMiss(cacheObsHit()))
	if got := cacheLogLines(buf); len(got) != 0 {
		t.Fatalf("首轮观测不应打日志：%v", got)
	}
}

// TestCacheMissOtherConversationNeverHitIsSilent 同一模型下，A 会话命中过不能给
// B 会话的整段未命中背书——这是旧「按模型 everHit」最典型的误报：B 从没热过，
// 它的 miss 不是「本可命中却重算」。
func TestCacheMissOtherConversationNeverHitIsSilent(t *testing.T) {
	buf := withCacheLog(t)
	c := newCacheMissSignal()
	at := time.Unix(1000, 0)

	// A 会话先命中，再把同模型的 everHit 维度「点亮」。
	c.noteAt(at, cacheObsHit())
	// B 会话连续两轮整段未命中：没有任何一轮命中过 → 不该 WARN。
	b := cacheObsMiss(cacheObsHit())
	b.ConvID, b.UID = "conv-B", "sess-B"
	c.noteAt(at.Add(time.Second), b)
	c.noteAt(at.Add(2*time.Second), b)
	// B 换会话这一轮会打一条「会话 id 变了」的 INFO（说明为什么没报），但绝不能 WARN。
	if got := cacheLogLines(buf); hasWarn(got) {
		t.Fatalf("从未命中过的会话不应 WARN：%v", got)
	}
	// A 会话此时真退化（同会话、同账号、同模型、规模没缩）→ 必须仍然 WARN。
	c.noteAt(at.Add(3*time.Second), cacheObsMiss(cacheObsHit()))
	warns := 0
	for _, l := range cacheLogLines(buf) {
		if strings.HasPrefix(l, "WARN: ") {
			warns++
		}
	}
	if warns != 1 {
		t.Fatalf("同会话退化应 WARN 一次，实际 %d 次：%v", warns, cacheLogLines(buf))
	}
}

// TestCacheMissWarnThrottlePerModel 保留旧的「每模型 10 分钟一条 WARN」节流：
// 冷却内重复不刷屏，过了冷却仍会再报（否则真问题只出现一次就永远消失）。
func TestCacheMissWarnThrottlePerModel(t *testing.T) {
	buf := withCacheLog(t)
	c := newCacheMissSignal()
	at := time.Unix(1000, 0)
	miss := cacheObsMiss(cacheObsHit())

	c.noteAt(at, cacheObsHit()) // 建立「曾命中」
	c.noteAt(at.Add(time.Second), miss)
	if got := cacheLogLines(buf); len(got) != 1 {
		t.Fatalf("第一条应 WARN：%v", got)
	}
	// 冷却内（+5min）重复不报。
	c.noteAt(at.Add(5*time.Minute), miss)
	if got := cacheLogLines(buf); len(got) != 1 {
		t.Fatalf("冷却内不应重复 WARN：%v", got)
	}
	// 过冷却（+11min）再报。
	c.noteAt(at.Add(11*time.Minute), miss)
	if got := cacheLogLines(buf); len(got) != 2 {
		t.Fatalf("冷却过后应再 WARN：%v", got)
	}
}

// TestCacheMissInfoThrottleIndependentOfWarn INFO 与 WARN 分开节流：一条「预期内」
// 的 INFO 不能把窗口内同模型的真 WARN 顶掉（共用槽位正是旧误报掩盖真问题的方式）。
func TestCacheMissInfoThrottleIndependentOfWarn(t *testing.T) {
	buf := withCacheLog(t)
	c := newCacheMissSignal()
	at := time.Unix(1000, 0)

	c.noteAt(at, cacheObsHit()) // conv-A 先命中
	// 换会话 → INFO（同一模型）：另一条会话 conv-other 取代 conv-A 成为「上一轮」。
	other := cacheObsMiss(cacheObsHit())
	other.ConvID, other.UID = "conv-other", "sess-other"
	c.noteAt(at.Add(time.Second), other)
	if got := cacheLogLines(buf); len(got) != 1 || !strings.HasPrefix(got[0], "INFO: ") {
		t.Fatalf("换会话应 INFO：%v", got)
	}
	// 同一模型、原会话 conv-A 真退化 → 仍在 10 分钟窗口内，但必须照常 WARN。
	c.noteAt(at.Add(2*time.Second), cacheObsMiss(cacheObsHit()))
	got := cacheLogLines(buf)
	if len(got) != 2 || !strings.HasPrefix(got[1], "WARN: ") {
		t.Fatalf("INFO 不应顶掉同模型的 WARN：%v", got)
	}
	// 同一 (模型, 原因) 的 INFO 冷却内不重复：再换一条会话，原因同为「换了会话」。
	third := cacheObsMiss(cacheObsHit())
	third.ConvID, third.UID = "conv-third", "sess-third"
	c.noteAt(at.Add(3*time.Second), third)
	if got := cacheLogLines(buf); len(got) != 2 {
		t.Fatalf("同原因 INFO 冷却内不应重复：%v", got)
	}
}

// TestCacheMissConvStateEviction 会话键是无限的，插入 600 个会话后状态数必须被
// 压回 cacheMissConvCap 以内（默认 512），且淘汰的是「最久没再观测」的那些。
func TestCacheMissConvStateEviction(t *testing.T) {
	buf := withCacheLog(t)
	c := newCacheMissSignal()
	at := time.Unix(1000, 0)

	for i := 0; i < 600; i++ {
		o := cacheObsMiss(cacheObsHit())
		o.ConvID = "conv-" + strconv.Itoa(i)
		o.UID = "sess-" + strconv.Itoa(i)
		c.noteAt(at.Add(time.Duration(i)*time.Second), o)
	}
	if got, want := len(c.conv), cacheMissConvCap; got != want {
		t.Fatalf("会话状态条数=%d，want %d（无上限会随长跑无界增长）", got, want)
	}
	if _, ok := c.conv["conv:conv-0"]; ok {
		t.Fatal("最久没再观测的会话应被淘汰")
	}
	if _, ok := c.conv["conv:conv-599"]; !ok {
		t.Fatal("最新观测的会话不应被淘汰")
	}
	if got := cacheLogLines(buf); len(got) != 0 {
		t.Fatalf("淘汰不该产生日志：%v", got)
	}
}

// TestCacheMissEvictionKeepsActiveConversation 淘汰判据是「最后一次观测时刻」而不是
// 插入顺序：长跑会话每轮都在刷新 at，必须留下，否则正在跑的对话会周期性丢对照。
func TestCacheMissEvictionKeepsActiveConversation(t *testing.T) {
	oldCap := cacheMissConvCap
	cacheMissConvCap = 4
	t.Cleanup(func() { cacheMissConvCap = oldCap })

	c := newCacheMissSignal()
	at := time.Unix(1000, 0)
	conv := func(id string, offset time.Duration) cacheObs {
		o := cacheObsMiss(cacheObsHit())
		o.ConvID, o.UID = id, "sess-"+id
		c.noteAt(at.Add(offset), o)
		return o
	}
	conv("c0", 0)
	conv("c1", time.Second)
	conv("c2", 2*time.Second)
	conv("c3", 3*time.Second)
	// 重新观测 c0（长跑会话），它的 at 变成最新之一。
	o := cacheObsMiss(cacheObsHit())
	o.ConvID, o.UID = "c0", "sess-c0"
	c.noteAt(at.Add(4*time.Second), o)
	// 再塞一个新会话 → 淘汰的应该是最久没观测的 c1，而不是刚刷新过的 c0。
	conv("c4", 5*time.Second)

	if _, ok := c.conv["conv:c0"]; !ok {
		t.Fatal("刚观测过的长跑会话被误淘汰")
	}
	if _, ok := c.conv["conv:c1"]; ok {
		t.Fatal("最久没观测的会话应被淘汰")
	}
	if len(c.conv) != cacheMissConvCap {
		t.Fatalf("状态条数=%d，want %d", len(c.conv), cacheMissConvCap)
	}
}

// TestCacheMissSmallPromptAndUnknownMissSilent 旧判据里「小前缀不报」与「上游没回
// prompt 时不报」必须保持不变。
func TestCacheMissSmallPromptAndUnknownMissSilent(t *testing.T) {
	buf := withCacheLog(t)
	c := newCacheMissSignal()
	at := time.Unix(1000, 0)
	small := cacheObsHit()
	small.Prompt, small.Hit, small.Miss = 500, 400, 100
	c.noteAt(at, small)
	c.noteAt(at.Add(time.Second), cacheObsMiss(small)) // prompt=500 < 1000
	c.noteCacheTokens("glm-5.3", 0, 0, 0)              // prompt 缺失
	if got := cacheLogLines(buf); len(got) != 0 {
		t.Fatalf("小前缀/prompt 缺失不应告警：%v", got)
	}
}
