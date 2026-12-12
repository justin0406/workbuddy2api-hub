// 保留积分软线（pool.reserve_credits_soft）与账号级覆盖（pool.reserve_credits_by_uid）：
// 默认 0（关闭，零回归）/ 文件覆盖 / 负值归零 / 空 uid 剔除。
package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReserveSoftDefaultOff(t *testing.T) {
	c := Default()
	if c.Pool.ReserveCreditsSoft != 0 {
		t.Errorf("reserve_credits_soft=%d want 0 (default off)", c.Pool.ReserveCreditsSoft)
	}
	if len(c.Pool.ReserveCreditsByUID) != 0 {
		t.Errorf("reserve_credits_by_uid=%v want empty", c.Pool.ReserveCreditsByUID)
	}
}

func TestReserveSoftFromFile(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(fp, []byte(`{"pool":{"reserve_credits_soft":200}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool.ReserveCreditsSoft != 200 {
		t.Errorf("reserve_credits_soft=%d want 200", c.Pool.ReserveCreditsSoft)
	}
}

func TestReserveSoftNegativeClamped(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(fp, []byte(`{"pool":{"reserve_credits_soft":-5}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	if c.Pool.ReserveCreditsSoft != 0 {
		t.Errorf("reserve_credits_soft=%d want 0 (negative clamped)", c.Pool.ReserveCreditsSoft)
	}
}

// 账号级覆盖：0 必须保留（清仓号语义），负值归零，空/空白 uid 剔除。
func TestReserveByUIDNormalized(t *testing.T) {
	fp := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(fp, []byte(`{"pool":{"reserve_credits_by_uid":{"u1":0,"u2":25,"neg":-3," ":7}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(fp)
	if err != nil {
		t.Fatal(err)
	}
	got := c.Pool.ReserveCreditsByUID
	if v, ok := got["u1"]; !ok || v != 0 {
		t.Errorf("u1=%v want 0（0 = 清仓号，必须保留）", v)
	}
	if got["u2"] != 25 {
		t.Errorf("u2=%v want 25", got["u2"])
	}
	if got["neg"] != 0 {
		t.Errorf("neg=%v want 0（负值归零）", got["neg"])
	}
	if _, ok := got[" "]; ok {
		t.Errorf("空白 uid 应剔除: %v", got)
	}
}
