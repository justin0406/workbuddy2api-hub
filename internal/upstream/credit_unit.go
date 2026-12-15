// credit_unit.go 积分单位判定：只有「对话积分」单位（credits）的套餐才计入余额。
//
// 背景（上游 issue #390/#392、ithtelab/workbuddy-manager #534，2026-12-15）：
// 账单里混着「Buddy AI体验版资源点包」（CapacityUnit=point，面额 15000），它不是
// 对话积分、实际不可用，却被当成余额累加——面板余额虚高 15000，真实余额耗尽后
// 才撞上游的「积分不足」。资源点包必须同时排除出余额、总额与到期分桶。
//
// 口径：
//   - CapacityUnit 为空时回退 OriginUnit；两者都空/空白按 credits 兼容旧响应与既有夹具；
//   - 单复数两种拼写都认（CN get-user-resource 实测 "credits"，本仓 global summary
//     夹具是 "credit"），大小写与首尾空白不敏感；
//   - 其余单位（point 等）一律不算积分。
package upstream

import "strings"

// IsCreditPackage 判断一个套餐是否是对话积分（CapacityUnit/OriginUnit = credits）。
func IsCreditPackage(capacityUnit, originUnit string) bool {
	unit := strings.TrimSpace(capacityUnit)
	if unit == "" {
		unit = strings.TrimSpace(originUnit)
	}
	switch strings.ToLower(unit) {
	case "", "credit", "credits":
		return true
	default:
		return false
	}
}
