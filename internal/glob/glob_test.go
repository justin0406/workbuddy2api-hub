package glob

import "testing"

// ---------------------------------------------------------------------------
// Match：'*' 在前/中/后、匹配空串、多个 '*'、大小写
// ---------------------------------------------------------------------------

func TestMatch(t *testing.T) {
	cases := []struct {
		pattern, s string
		want       bool
		why        string
	}{
		// 星号在后：族名通配的主用例。
		{"hy4*", "hy4-preview", true, "'*' 在后：整族覆盖"},
		{"hy4*", "hy4-preview-1", true, "'*' 在后：整族覆盖（尾号）"},
		{"hy4*", "hy4", true, "'*' 必须能匹配空串（族名自己算族的一员）"},
		{"hy4*", "xhy4", false, "首段锚定串首，不能命中 xhy4"},
		{"hy4*", "hy", false, "首段比 s 长"},
		// 星号在前。
		{"*preview", "hy4-preview", true, "'*' 在前：后缀族"},
		{"*preview", "preview", true, "'*' 在前也能匹配空串"},
		{"*preview", "preview-x", false, "尾段锚定串尾"},
		// 星号在中。
		{"hy4*-1", "hy4-preview-1", true, "'*' 在中：前后两段都要锚定"},
		{"hy4*-1", "hy4-1", true, "中间可以空"},
		{"hy4*-1", "hy4-preview-2", false, "尾段不匹配"},
		{"hy4*-1", "hy4-1-x", false, "尾段不锚在串尾"},
		// 仅一个 '*'，两侧都不空但中间必须占位。
		{"a*b", "ab", true, "'*' 匹配空串（最小边界）"},
		{"a*b", "axb", true, "中间一个字符"},
		{"a*b", "ba", false, "顺序反了"},
		// 多个 '*'：切段 + 顺序子串查找。
		{"*a*b*", "xaybz", true, "两段顺序命中（尾段也锚定）"},
		{"*a*b*", "xbyaz", false, "顺序反了必须不命中"},
		{"*hy4*b", "xhy4yb", true, "中段与尾段各自锚定：hy4 在最后那个 b 之前"},
		{"hy4-*-*", "hy4-preview-1", true, "两段顺序：preview 在 1 之前"},
		{"hy4-*-*", "hy4-1-preview", true, "两段顺序：两种顺序都能被同一条模板吃掉"},
		{"**", "whatever", true, "连续 '*' 等价于 '*'"},
		{"hy4**", "hy4-x", true, "连续 '*' 不与单 '*' 区分"},
		{"*", "", true, "孤零零一个 '*' 命中空串"},
		{"*", "hy4", true, "孤零零一个 '*' 命中任意串"},
		// 大小写不敏感。
		{"HY4*", "hy4-preview-1", true, "pattern 大写、s 小写也要命中"},
		{"hy4*", "HY4-PREVIEW-1", true, "s 大写也要命中"},
		{"Hy4-Preview-1", "hy4-preview-1", true, "整体大小写混写"},
		// 不含 '*'：等价于忽略大小写的相等（改造前那条精确比较）。
		{"hy4-preview", "hy4-preview", true, "无 '*' 精确相等"},
		{"hy4-preview", "HY4-PREVIEW", true, "无 '*' 也只忽略大小写、不做前缀"},
		{"hy4-preview", "hy4-preview-1", false, "无 '*' 不能前缀匹配（零行为变化的关键）"},
		{"hy4", "hy4-preview", false, "无 '*' 时 'hy4' 不该拦住 'hy4-preview'"},
		// 非元字符按字面量处理：这正是相对 path.Match/regexp 的口径。
		{"hy4?", "hy4x", false, "'?' 是字面量，不是通配"},
		{"hy4?", "hy4?", true, "'?' 按字面量命中"},
		{"hy4[1]", "hy41", false, "'[]' 是字面量，不是字符类"},
		{"hy4[1]", "hy4[1]", true, "'[]' 按字面量命中"},
	}
	for _, c := range cases {
		if got := Match(c.pattern, c.s); got != c.want {
			t.Errorf("Match(%q, %q) = %v，期望 %v（%s）", c.pattern, c.s, got, c.want, c.why)
		}
	}
}

// ---------------------------------------------------------------------------
// MatchCapture：恰一个 '*' 才捕获，且保留原始大小写
// ---------------------------------------------------------------------------

func TestMatchCapture(t *testing.T) {
	cases := []struct {
		pattern, s  string
		wantCapture string
		wantOK      bool
		why         string
	}{
		{"hy4-*", "hy4-Preview-2", "Preview-2", true, "返回原文子串，保留原始大小写"},
		{"hy4*", "hy4-preview", "-preview", true, "捕获可以带连接符"},
		{"hy4*", "hy4", "", true, "'*' 覆盖空串时捕获是空串，但 ok=true"},
		{"*preview", "hy4-preview", "hy4-", true, "前缀星号捕获的是前面那段"},
		{"hy4*-1", "hy4-Preview-1", "-Preview", true, "'*' 在中段，捕获含中间连接符"},
		{"*", "hy4", "hy4", true, "只有 '*' 时捕获得整个串"},
		{"hy4-*", "HY4-PREVIEW", "PREVIEW", true, "比较忽略大小写，但捕获值仍是原文"},
		// 不满足「恰一个 '*'」→ 一律 false，由调用方回落到 Match。
		{"hy4", "hy4", "", false, "0 个 '*' 不捕获"},
		{"hy4", "hy4-preview", "", false, "0 个 '*' 哪怕前缀相同也不捕获"},
		{"*a*b", "xaybz", "", false, "2 个 '*' 不猜「哪段被捕获」"},
		{"hy4-*-*", "hy4-preview-1", "", false, "2 个 '*'"},
		{"**", "x", "", false, "连续 '*' 也算 2 个"},
		// 首尾不匹配。
		{"hy4-*", "glm-5.3", "", false, "前缀不匹配"},
		{"hy4*-1", "hy4-preview-2", "", false, "尾段不匹配"},
		{"ab*bd", "abd", "", false, "首尾段重叠（'ab'+'bd' 比 'abd' 长，'*' 不能吞掉已占用的字符）"},
		{"ab*cd", "abc", "", false, "比首尾两段还短"},
	}
	for _, c := range cases {
		got, ok := MatchCapture(c.pattern, c.s)
		if ok != c.wantOK || got != c.wantCapture {
			t.Errorf("MatchCapture(%q, %q) = (%q, %v)，期望 (%q, %v)（%s）",
				c.pattern, c.s, got, ok, c.wantCapture, c.wantOK, c.why)
		}
	}
}

// ---------------------------------------------------------------------------
// ExpandStar：无 '*' 原样返回；有多个 '*' 只换第一个
// ---------------------------------------------------------------------------

func TestExpandStar(t *testing.T) {
	cases := []struct {
		template, capture, want string
		why                     string
	}{
		{"hy4-preview-*", "2", "hy4-preview-2", "替换单个占位"},
		{"*-pro", "kimi-k3", "kimi-k3-pro", "占位在前"},
		{"hy4-*", "", "hy4-", "捕获为空串也照替换"},
		{"hy4-preview", "2", "hy4-preview", "无 '*' 原样返回（不改写调用方输入）"},
		// 只换第一个：capture 来自**一个** '*'，第二个 '*' 没有捕获来源，
		// 全部替换等于把同一个值复制到多个位置（调用方没说过）。留字面量让它暴露出来。
		{"hy4-*-*", "preview", "hy4-preview-*", "多个 '*' 只换第一个，其余保留字面量"},
		{"*x*", "A", "Ax*", "同上：第二个 '*' 不动"},
	}
	for _, c := range cases {
		if got := ExpandStar(c.template, c.capture); got != c.want {
			t.Errorf("ExpandStar(%q, %q) = %q，期望 %q（%s）", c.template, c.capture, got, c.want, c.why)
		}
	}
}

// ---------------------------------------------------------------------------
// 交叉一致性：Match 为真才可能捕获；捕获值回填后必须仍然相等
// ---------------------------------------------------------------------------

// 单 '*' 情形下三条 API 必须自洽：能用 MatchCapture 捕获的，Match 一定为真，
// 且把捕获值塞回模板（ExpandStar）拿到的就是 s 本身。任何一条不成立，说明包内
// 对「一个 '*'」的三种解释已经跑偏——这种漂移在别处只会表现为「规则时灵时不灵」。
func TestMatchCaptureConsistentWithMatch(t *testing.T) {
	patterns := []string{"hy4-*", "*preview", "hy4*-1", "*", "*-pro"}
	subjects := []string{"hy4-preview", "hy4", "preview", "glm-5.3", "", "kimi-k3-pro"}
	for _, p := range patterns {
		for _, s := range subjects {
			cap, ok := MatchCapture(p, s)
			if !ok {
				continue
			}
			if !Match(p, s) {
				t.Errorf("MatchCapture(%q, %q) 成功，但 Match 为 false（两套口径不一致）", p, s)
			}
			if got := ExpandStar(p, cap); got != s {
				t.Errorf("ExpandStar(%q, %q) = %q，期望回到原串 %q", p, cap, got, s)
			}
		}
	}
}
