// modelrules.go 「模型规则」：按规则批量控制「哪些账号能用哪些模型」。
//
// 需求背景：昂贵模型（deepseek-v4-pro、kimi-k3.1-pro 这类）只对少数账号开放，其余
// 账号只用便宜又常用的模型——否则一个账号把自己的额度打穿，整个池子连便宜模型都
// 跟着没得用。
//
// 与 toggle.go 的 modelOff 的关系：modelOff 是「手动关掉某个账号的某个模型」，
// 点对点、逐条；本文件是它的批量版本——规则是**命名的一组模型 + 黑/白模式**，
// 挂到账号上即刻生效，改规则内容时所有挂了它的账号一起变（不用逐个账号重设）。
// 两者在 healthyForModel 里叠加判定，都遵循「人工意图优先于自动机制」。
//
// 语义：
//
//	deny  黑名单：规则里的模型**不可用**；
//	allow 白名单：**只有**规则里的模型可用，列表外的全部不可用。
//
// 一个账号可以挂多条：
//   - 多条 deny 取并集（任何一条命中即禁用）；
//   - 多条 allow 取并集（被任何一条放行即可用）；
//   - allow 与 deny 同时存在时 **deny 优先**（显式禁用比"允许列表"更明确）。
//
// 存储：规则本身与「账号 → 规则 id」都进 state.json（永久语义，重启不丢），
// 运行期把规则展开成账号上的两个 map（ruleDeny / ruleAllow）供 pick 快查。
//
// 通配：规则里的模型名可含单个 '*'（'hy4*' 覆盖 hy4 / hy4-preview / hy4-preview-1
// 这整个族）。展开时**原样保留**带 '*' 的条目，判定时才用 glob.Match 匹配；
// 不含 '*' 的条目仍走原来的精确比较路径，判定结果与加通配之前逐字相同。
package pool

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/glob"
)

// 规则模式。
const (
	RuleModeDeny  = "deny"
	RuleModeAllow = "allow"
)

// ModelRule 一条模型规则。
//
// Models 里的模型名可含单个 '*'（'hy4*' 一次覆盖 hy4 / hy4-preview / hy4-preview-1
// 整个族，不必逐条列；不带 '*' 的条目仍走精确名匹配，见 ruleSetHas）。
type ModelRule struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Mode   string   `json:"mode"`   // deny | allow
	Models []string `json:"models"` // 模型名，可带 cn:/global: 前缀（区分域）；匹配时按账号域过滤后取裸名
	// MinCredits 积分线（issue #309）：>0 时这条**黑名单**只在账号积分低于该线时生效，
	// 高积分的号照旧能用这些模型。「低分的号别跑贵模型」是这条唯一的用途；白名单配积分线
	// 意味着「低分的号只能用这几个」，语义与展开方式都不同（展开是运行期快照，做不到
	// 按余额切换），所以 allow + 积分线直接拒绝，不猜运维想要哪一个。
	MinCredits int64     `json:"min_credits,omitempty"`
	Note       string    `json:"note,omitempty"`
	UpdatedAt  time.Time `json:"updated_at,omitempty"`
}

func newRuleID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// 随机源不可用时退回时间戳，宁可碰撞也不 panic（规则 id 只用于引用）。
		return "r" + time.Now().Format("150405.000000")
	}
	return hex.EncodeToString(b[:])
}

// normalizeRuleModel 归一化模型名：去空白、小写；**保留 realm 前缀**。
//
// 前缀是区分依据：cn:hy4std 与 global:hy4std 走两套上游、两拨账号，剥掉就分不开了。
// 小写是安全的：上游模型 id 本身全小写，而运维手抄时大小写很随意。
// 旧规则里存的是裸名，匹配时按「裸名 = 两个域都命中」兼容（见 ruleSetHas）。
func normalizeRuleModel(m string) string {
	return strings.ToLower(strings.TrimSpace(m))
}

// splitRealmModel 把规则里的模型名拆成 realm 前缀与裸名：cn:hy4std → ("cn","hy4std")；
// 没有前缀时 realm 为空（早期按裸名存的规则，语义是「不分域」）。
func splitRealmModel(m string) (string, string) {
	if i := strings.Index(m, ":"); i >= 0 {
		return strings.ToLower(m[:i]), m[i+1:]
	}
	return "", m
}

// ruleSetHas 判断一组规则模型名里是否命中 model。
// 集合里存的**一律是裸名**（展开时已按账号 realm 过滤并剥前缀）：运行期选号拿到的
// 是裸模型名（见 handler 的 curModel），带前缀存会永远匹配不上。
//
// 单星号通配：集合里含 '*' 的条目按 internal/glob 匹配，用来一次覆盖整个模型族
// （hy4* → hy4 / hy4-preview / hy4-preview-1）。口径与精确比较**对齐**：
//   - 大小写不敏感。规则串在 normalizeRuleModel 里已 lower、入参在 blockedByRules 里
//     也 lower，所以「精确匹配」本来就不区分大小写；glob.Match 跟着这条口径走
//     （见该包注释），通配没有比精确更严——否则会出现「逐条列能拦住、换成 hy4* 反而
//     拦不住」这种最难排查的不一致。
//   - 不含 '*' 的条目**仍然只走下面两次 map 查表**，完全不经过 glob。零行为变化是硬
//     要求：老规则的判定结果与代码路径都不变（测试见 TestModelRuleGlobExactUnchanged）。
func ruleSetHas(set map[string]struct{}, model string) bool {
	if _, ok := set[model]; ok {
		return true
	}
	bare := model
	if i := strings.Index(model, ":"); i >= 0 {
		bare = model[i+1:]
		if _, ok := set[bare]; ok {
			return true
		}
	}
	// 精确两次查表都没命中，才扫一遍含 '*' 的条目。集合里没有通配时这圈是纯否定，
	// 结果与改造前逐字相同（只是多扫了几个短字符串）。
	if rulePatternHas(set, model) {
		return true
	}
	return bare != model && rulePatternHas(set, bare)
}

// rulePatternHas 用通配口径判断 set 里含 '*' 的条目是否命中 model。
// 只挑含 '*' 的键：不含 '*' 的条目由调用方的精确查表负责，这里再比一次没有意义，
// 也会让「精确」与「通配」两条路径的语义悄悄合并（正是零行为变化要避免的）。
func rulePatternHas(set map[string]struct{}, model string) bool {
	for pat := range set {
		if strings.ContainsRune(pat, '*') && glob.Match(pat, model) {
			return true
		}
	}
	return false
}

// ruleMinCreditsFor 返回积分线表里对 model 生效的那条线（ok=false = 这条规则没管这个模型）。
//
// 精确键优先（老路径：一次 map 查表，零行为变化）；含 '*' 的键再按通配匹配，
// 多条线取**最高**：与 recomputeRulesLocked 里「同一模型多条线取最高」同一口径——
// 每条线都要求「低于它才拦」，只有取高线才是这些规则的并集。
func ruleMinCreditsFor(table map[string]int64, model string) (int64, bool) {
	line, ok := table[model]
	for pat, l := range table {
		if !strings.ContainsRune(pat, '*') || !glob.Match(pat, model) {
			continue
		}
		if !ok || l > line {
			line, ok = l, true
		}
	}
	return line, ok
}

// normalizeRule 校验并归一化一条规则（写入口统一走这里）。
func normalizeRule(in ModelRule) (ModelRule, error) {
	out := in
	out.Name = strings.TrimSpace(out.Name)
	if out.Name == "" {
		return out, errors.New("规则名不能为空")
	}
	if len([]rune(out.Name)) > 40 {
		return out, errors.New("规则名最长 40 字")
	}
	switch strings.ToLower(strings.TrimSpace(out.Mode)) {
	case RuleModeDeny, "blacklist", "black":
		out.Mode = RuleModeDeny
	case RuleModeAllow, "whitelist", "white":
		out.Mode = RuleModeAllow
	default:
		return out, errors.New("模式只能是 deny（禁用）或 allow（只允许）")
	}
	if out.MinCredits < 0 {
		return out, errors.New("积分线不能为负（0 = 不限积分）")
	}
	if out.MinCredits > 0 && out.Mode == RuleModeAllow {
		return out, errors.New("积分线只支持黑名单（白名单配积分线会变成「低分号只能用这几个」，语义不同，请用黑名单圈出贵模型）")
	}
	seen := map[string]struct{}{}
	models := make([]string, 0, len(out.Models))
	for _, m := range out.Models {
		n := normalizeRuleModel(m)
		if n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		models = append(models, n)
	}
	if len(models) == 0 {
		return out, errors.New("至少要勾选一个模型")
	}
	sort.Strings(models)
	out.Models = models
	out.Note = strings.TrimSpace(out.Note)
	out.UpdatedAt = time.Now()
	return out, nil
}

// Rules 返回全部规则（按名字、id 排序，输出稳定）。
func (p *Pool) Rules() []ModelRule {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]ModelRule, 0, len(p.rules))
	for _, r := range p.rules {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Rule 按 id 取一条规则。
func (p *Pool) Rule(id string) (ModelRule, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	r, ok := p.rules[id]
	return r, ok
}

// UpsertRule 新建（ID 为空）或更新一条规则。返回落库后的规则。
func (p *Pool) UpsertRule(in ModelRule) (ModelRule, error) {
	r, err := normalizeRule(in)
	if err != nil {
		return r, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rules == nil {
		p.rules = map[string]ModelRule{}
	}
	if r.ID == "" {
		r.ID = newRuleID()
	} else if _, ok := p.rules[r.ID]; !ok {
		// 带 id 只可能是「改已有规则」：未知 id 直接拒绝，避免拼错 id 悄悄建出一条
		// 没人挂的新规则（面板新建走空 id，编辑走已有 id）。
		return r, errors.New("规则不存在: " + r.ID)
	}
	p.rules[r.ID] = r
	// 规则内容变了 → 所有挂了它的账号重新展开。
	p.recomputeRulesLocked()
	p.dirty.Store(true)
	return r, nil
}

// DeleteRule 删除规则，并从所有账号上摘掉引用。
func (p *Pool) DeleteRule(id string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.rules[id]; !ok {
		return false
	}
	delete(p.rules, id)
	for _, e := range p.byUID {
		if len(e.ruleIDs) == 0 {
			continue
		}
		kept := e.ruleIDs[:0]
		for _, rid := range e.ruleIDs {
			if rid != id {
				kept = append(kept, rid)
			}
		}
		e.ruleIDs = kept
	}
	p.recomputeRulesLocked()
	p.dirty.Store(true)
	return true
}

// AssignRules 设置某账号挂的规则集合（整体替换）。返回落库后的 id 列表。
func (p *Pool) AssignRules(uid string, ids []string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.byUID[uid]
	if !ok {
		return nil, errors.New("账号不存在")
	}
	want := make([]string, 0, len(ids))
	seen := map[string]struct{}{}
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := p.rules[id]; !ok {
			return nil, errors.New("规则不存在: " + id)
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		want = append(want, id)
	}
	sort.Strings(want)
	e.ruleIDs = want
	p.recomputeRulesLocked()
	p.dirty.Store(true)
	return append([]string(nil), want...), nil
}

// ApplyRule 把一条规则批量挂到 uids（assigned=true）或从这些账号上摘掉（false）。
//
// 只增删**这一条**规则的引用，账号原有的其它规则原样保留——规则卡片上的「应用」
// 走这条路：账号多的池子里，逐个账号「配置」太慢（19 个账号就要点 19 次弹窗）。
// 返回真正发生变化的账号数；规则 id 不存在时报错，避免把野 id 写进账号。
func (p *Pool) ApplyRule(id string, uids []string, assigned bool) (int, error) {
	id = strings.TrimSpace(id)
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.rules[id]; !ok {
		return 0, errors.New("规则不存在: " + id)
	}
	changed := 0
	for _, uid := range uids {
		e, ok := p.byUID[uid]
		if !ok {
			continue
		}
		has := false
		for _, x := range e.ruleIDs {
			if x == id {
				has = true
				break
			}
		}
		if has == assigned {
			continue // 已经是想要的状态，不计入变化
		}
		next := make([]string, 0, len(e.ruleIDs)+1)
		for _, x := range e.ruleIDs {
			if x != id {
				next = append(next, x)
			}
		}
		if assigned {
			next = append(next, id)
		}
		sort.Strings(next)
		e.ruleIDs = next
		changed++
	}
	if changed > 0 {
		p.recomputeRulesLocked()
		p.dirty.Store(true)
	}
	return changed, nil
}

// RuleIDsOf 返回某账号挂的规则 id（复数拷贝，调用方可安全持有）。
func (p *Pool) RuleIDsOf(uid string) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return nil
	}
	return append([]string(nil), e.ruleIDs...)
}

// RuleAccountCounts 统计每条规则被多少账号挂着（面板列表展示用）。
func (p *Pool) RuleAccountCounts() map[string]int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := map[string]int{}
	for _, e := range p.byUID {
		for _, id := range e.ruleIDs {
			out[id]++
		}
	}
	return out
}

// RuleAssignments 返回「账号 uid → 挂着的规则 id」全量映射（面板右栏一次性拿全）。
func (p *Pool) RuleAssignments() map[string][]string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[string][]string, len(p.byUID))
	for uid, e := range p.byUID {
		if len(e.ruleIDs) == 0 {
			continue
		}
		out[uid] = append([]string(nil), e.ruleIDs...)
	}
	return out
}

// recomputeRulesLocked 把规则展开到每个账号的 ruleDeny / ruleAllow 快查表。
// 调用方必须已持写锁。删除规则后残留的 id 引用也会在这里被摘掉（防御性）。
func (p *Pool) recomputeRulesLocked() {
	for _, e := range p.byUID {
		p.recomputeEntryRulesLocked(e)
	}
}

// recomputeEntryRulesLocked 按当前凭证 realm 展开单个账号的规则缓存。
// 调用方必须已持写锁；换凭证 / parked 复活时单独重算该 entry，避免全量 O(N) 重算。
func (p *Pool) recomputeEntryRulesLocked(e *entry) {
	e.ruleDeny = nil
	e.ruleDenyLow = nil
	e.ruleAllow = nil
	e.ruleHasAllow = false
	if len(e.ruleIDs) == 0 {
		return
	}
	realm := e.a.Realm()
	// 只按「已装载的规则」展开集合，**不改写 e.ruleIDs**：装载顺序是先账号
	// （带着 id）后规则本体，若在这里按"规则不存在"剔除引用，账号挂的规则会在
	// 每次重启后被清空（state.json 里明明还有）。真删除规则时由 DeleteRule 摘引用。
	for _, id := range e.ruleIDs {
		r, ok := p.rules[id]
		if !ok {
			continue
		}
		if r.Mode == RuleModeAllow {
			// 先按域收一遍：一条 allow 规则若在本账号所属域**一个模型都没命中**
			// （典型是 global 号挂了纯 cn: 的白名单），视作这条规则没挂——否则
			// ruleHasAllow 会把这个号对所有模型封死，而面板上它只是「挂了一条
			// 白名单」，看起来毫无异常。跨域写错规则的意图几乎必然是「这个号
			// 只用这几个模型」，不是「这个号什么都不能用」。
			matched := make(map[string]struct{}, len(r.Models))
			for _, m := range r.Models {
				rm, bare := splitRealmModel(m)
				if rm != "" && realm != "" && rm != realm {
					continue // 别的域的规则与本账号无关（cn:hy4std ≠ global:hy4std）
				}
				matched[bare] = struct{}{}
			}
			if len(matched) == 0 {
				continue
			}
			e.ruleHasAllow = true
			if e.ruleAllow == nil {
				e.ruleAllow = map[string]struct{}{}
			}
			for m := range matched {
				e.ruleAllow[m] = struct{}{}
			}
			continue
		}
		if e.ruleDeny == nil {
			e.ruleDeny = map[string]struct{}{}
		}
		for _, m := range r.Models {
			rm, bare := splitRealmModel(m)
			if rm != "" && realm != "" && rm != realm {
				continue
			}
			if r.MinCredits > 0 {
				// 带积分线的黑名单单独存：拦不拦取决于运行期余额，不能展开进
				// ruleDeny（那等于「永远拦」）。同一模型多条线取最高的一条：
				// 两条都要求「低于各自的线才拦」，取高线才是并集。
				if e.ruleDenyLow == nil {
					e.ruleDenyLow = map[string]int64{}
				}
				if e.ruleDenyLow[bare] < r.MinCredits {
					e.ruleDenyLow[bare] = r.MinCredits
				}
				continue
			}
			// 带 '*' 的条目原样入集合：展开这一层不做匹配，只按域过滤，
			// 通配留给判定时的 rulePatternHas（展开是每个账号一次的写路径，
			// 逐模型匹配是每次选号都要跑的读路径，两边不混）。
			e.ruleDeny[bare] = struct{}{}
		}
	}
}

// blockedByRules 报告该账号对 model 是否被模型规则拦住。
// 空 model → false（同 modelOffed：没有具体模型就不做模型级判断）。
func (e *entry) blockedByRules(model string) bool {
	if model == "" {
		return false
	}
	// 规则集合里存的是裸名（已按 realm 过滤），这里同样把入参归一：选号链路传的是
	// 裸名（handler 的 curModel = bareModel），面板/排查链路可能带前缀。
	_, model = splitRealmModel(normalizeRuleModel(model))
	if e.ruleHasAllow {
		if !ruleSetHas(e.ruleAllow, model) {
			return true // 白名单之外
		}
	}
	if ruleSetHas(e.ruleDeny, model) {
		return true // 显式禁用优先
	}
	// 积分线：余额低于线才拦，高积分的号不受影响。余额未知（新号还没跑过余额刷新）
	// 按 0 算，也就是照拦——宁可暂时少用个还没摸清余额的号，也别让它去跑贵模型。
	// 线本身也可能是通配条目（'hy4*'），多条线取最高；精确键仍走一次 map 查表。
	if line, ok := ruleMinCreditsFor(e.ruleDenyLow, model); ok && e.credits < line {
		return true
	}
	return false
}

// RuleBlocked 供面板/日志排查：某账号是否被规则拦了某模型。
func (p *Pool) RuleBlocked(uid, model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	e, ok := p.byUID[uid]
	if !ok {
		return false
	}
	return e.blockedByRules(normalizeRuleModel(model))
}

// RulesBlockedForRealm 统计本域内「本来可选、却被模型规则拦住」的账号数，
// 以及本域参与选号的账号总数（禁用/暂停号不计，与 ModelBlockedForRealm 同口径）。
//
// 用途：选号失败时区分「号都挂着但还是不行」。冷却会自愈、规则不会——两者都落
// no_healthy_account（503）时客户端只会当上游抖动重试，所以调用方拿到
// blocked == eligible 时应当回一个可辨识的 4xx（如 model_not_allowed）。
func (p *Pool) RulesBlockedForRealm(model, realm string) (blocked, eligible int) {
	if model == "" {
		return 0, 0
	}
	_, bare := splitRealmModel(normalizeRuleModel(model))
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, e := range p.byUID {
		if realm != "" && e.a.Realm() != realm {
			continue
		}
		if e.disabled || e.paused {
			continue
		}
		eligible++
		if e.blockedByRules(bare) {
			blocked++
		}
	}
	return blocked, eligible
}
