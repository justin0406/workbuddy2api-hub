// accounts_export.go 账号导出接口与 TSV 字段转义（WB-C-20 自 import.go 拆出，逻辑未改）。
package panel

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

// exportAccount 导出文件里的单个账号（扁平对象，导入侧 decodeCockpitOne 直接吃）。
// 字段顺序即 JSON 输出顺序，保持与旧版逐字节同形（story: 旧脚本按文本对比）。
type exportAccount struct {
	UID          string `json:"uid"`
	Nickname     string `json:"nickname,omitempty"`
	Domain       string `json:"domain,omitempty"`
	Realm        string `json:"realm,omitempty"`
	EnterpriseID string `json:"enterprise_id,omitempty"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ExpiresAt    int64  `json:"expires_at,omitempty"` // 秒（导入侧按 1e11 分界也认毫秒）
	Group        string `json:"group,omitempty"`      // 面板分组标签（随包带走，跨实例迁移不丢）
	Remark       string `json:"remark,omitempty"`     // 面板备注
}

// accountsExport 批量导出账号凭证。
//
//	POST /panel/api/accounts/export[?uids=u1,u2][&format=json|zip]
//
// format=json（缺省）输出 {"accounts":[{uid,nickname,domain,realm,enterprise_id,
// access_token,refresh_token,expires_at,group,remark}]}，与导入同形——导出的文件直接
// 喂给另一个实例的 /panel/api/import/cockpit 就能搬过去。uids 缺省 = 全部；出现未知
// uid 时整体 400，不静默少导（少导一个号比报错更难发现）。
//
// format=zip 每个号一个 workbuddy-001.json，外加 _manifest.tsv（file/uid/nickname/
// realm/group/remark），适合按号分发或归档。
//
// 两个边界：
//   - 这是**凭证转储**（含 refresh_token），只该发给可信的人：口令模式下还要过一次
//     requirePanelPassword 二次校验（不走已验证 token 缓存，用当前信封重算 PBKDF2）。
//   - 含备注与分组（运维手写的标签，跨实例迁移时跟着走），但**不含**其余运行态（暂停 / 禁用）：
//     那些在 state.json 里，不跟着凭证走，所以导出再导入不会把「已被限流的号」一起带过去。
func (p *Panel) accountsExport(w http.ResponseWriter, r *http.Request) {
	if !p.requirePanelPassword(w, r) {
		return
	}
	auths, err := auth.LoadDir(p.cfg.AuthDir)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "读取 auth_dir 失败："+err.Error())
		return
	}

	q := r.URL.Query()
	format := strings.ToLower(strings.TrimSpace(q.Get("format")))
	if format == "" {
		format = "json"
	}
	if format != "json" && format != "zip" {
		writeErr(w, http.StatusBadRequest, "format 只支持 json 或 zip")
		return
	}

	want := parseUIDList(q["uids"])
	chosen := auths
	if len(want) > 0 {
		byUID := make(map[string]*auth.Auth, len(auths))
		for _, a := range auths {
			byUID[a.UID] = a
		}
		chosen = make([]*auth.Auth, 0, len(want))
		var missing []string
		for _, uid := range want {
			a, ok := byUID[uid]
			if !ok {
				missing = append(missing, uid)
				continue
			}
			chosen = append(chosen, a)
		}
		if len(missing) > 0 {
			writeErr(w, http.StatusBadRequest, "未知 uid: "+strings.Join(missing, ", ")+"（一个都不导出）")
			return
		}
	}

	list := make([]exportAccount, 0, len(chosen))
	for _, a := range chosen {
		item := exportAccount{
			UID:          a.UID,
			Nickname:     a.Nickname,
			Domain:       a.DomainValue(),
			Realm:        a.Realm(),
			EnterpriseID: a.EnterpriseID,
			AccessToken:  a.AccessTokenValue(),
			RefreshToken: a.RefreshTokenValue(),
			ExpiresAt:    a.ExpiresAt,
		}
		// 标签在池里（state.json），不在凭证文件里；池为 nil 时（只做凭证转储的调用方）
		// 退化为不带标签，而不是 panic。
		if p.cfg.Pool != nil {
			if st, ok := p.cfg.Pool.Status(a.UID); ok {
				item.Group = st.Group
				item.Remark = st.Remark
			}
		}
		list = append(list, item)
	}
	// 按 uid 排序：导出的是给人对比/存档的文件，顺序得稳定。
	sort.Slice(list, func(i, j int) bool { return list[i].UID < list[j].UID })

	stamp := cst.Now().Format("20060102-1504")
	if format == "zip" {
		entries := make([]transferEntry, 0, len(list)+1)
		var manifest strings.Builder
		manifest.WriteString("file	uid	nickname	realm	group	remark\n")
		for i, item := range list {
			name := fmt.Sprintf("workbuddy-%03d.json", i+1)
			body, err := json.Marshal(item)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "encode account: "+err.Error())
				return
			}
			entries = append(entries, transferEntry{name: name, data: body})
			fmt.Fprintf(&manifest, "%s	%s	%s	%s	%s	%s\n",
				name, tsvField(item.UID), tsvField(item.Nickname), tsvField(item.Realm),
				tsvField(item.Group), tsvField(item.Remark))
		}
		entries = append(entries, transferEntry{name: "_manifest.tsv", data: []byte(manifest.String())})
		data, err := buildTransferZip(entries)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "build zip: "+err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		w.Header().Set("Content-Disposition", `attachment; filename="wb2api-accounts-`+stamp+`.zip"`)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
		return
	}

	w.Header().Set("Content-Disposition", `attachment; filename="wb2api-accounts-`+stamp+`.json"`)
	writeJSON(w, http.StatusOK, map[string]any{"accounts": list})
}

// tsvField 把制表/换行替换成空格：_manifest.tsv 靠 	 切列，值里带分隔符会错行。
func tsvField(s string) string {
	return strings.NewReplacer("	", " ", "\r", " ", "\n", " ").Replace(s)
}

// parseUIDList 解析 uids 查询参数：重复参数与逗号串都认，去重并保序。
func parseUIDList(values []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, v := range values {
		for _, part := range strings.Split(v, ",") {
			uid := strings.TrimSpace(part)
			if uid == "" || seen[uid] {
				continue
			}
			seen[uid] = true
			out = append(out, uid)
		}
	}
	return out
}
