package upstream

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

// TestIsCreditPackage 单位判定表：缺失/空白/单复数/大小写都算积分，point 等不算。
func TestIsCreditPackage(t *testing.T) {
	cases := []struct {
		capacity, origin string
		want             bool
	}{
		{"", "", true},               // 旧响应/夹具无该字段：按 credits 兼容
		{"  ", "  ", true},           // 纯空白同理
		{"credits", "credits", true}, // CN get-user-resource 实测拼写
		{"credit", "", true},         // 本仓 global summary 夹具拼写
		{"CREDITS", "", true},
		{" credits ", "", true},
		{"", "credits", true},       // CapacityUnit 缺 → 回退 OriginUnit
		{"", "point", false},        // 回退后仍不是积分
		{"point", "point", false},   // 资源点包
		{"points", "", false},       //
		{"token", "credits", false}, // CapacityUnit 优先，不看 OriginUnit
	}
	for _, c := range cases {
		if got := IsCreditPackage(c.capacity, c.origin); got != c.want {
			t.Errorf("IsCreditPackage(%q,%q)=%v want %v", c.capacity, c.origin, got, c.want)
		}
	}
}

// TestUserResourceSnapshotSkipsPointPackages CN 个人号：资源点包（15000）不进
// 余额、总额与到期分桶；缺 CapacityUnit 的旧包照旧计入（零回归）。
func TestUserResourceSnapshotSkipsPointPackages(t *testing.T) {
	soon := time.Now().In(softRateResetLoc).Add(48 * time.Hour).Truncate(time.Second)
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/v2/billing/meter/get-user-resource") {
			return nil, errors.New("wrong path: " + r.URL.Path)
		}
		return jsonResp(200, `{"code":0,"data":{"Response":{"Data":{"Accounts":[`+
			`{"PackageName":"基础","CapacityUnit":"credits","OriginUnit":"credits","CycleCapacitySize":500,"CycleCapacityRemain":500,"CycleEndTime":"`+soon.Format(packageEndLayout)+`"},`+
			`{"PackageName":"Buddy AI体验版资源点包","CapacityUnit":"point","OriginUnit":"point","CycleCapacitySize":15000,"CycleCapacityRemain":15000,"CycleEndTime":"`+soon.Format(packageEndLayout)+`"},`+
			`{"PackageName":"旧包","CycleCapacitySize":100,"CycleCapacityRemain":100,"CycleEndTime":"`+soon.Format(packageEndLayout)+`"}`+
			`]}}}}`), nil
	})
	remain, total, expiring, _, _, buckets, err := c.UserResourceSnapshot(&auth.Auth{AccessToken: "at", UID: "u1"}, 168*time.Hour)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if remain != 600 || total != 600 {
		t.Errorf("remain/total=%d/%d want 600/600（资源点包 15000 不得计入）", remain, total)
	}
	if expiring != 600 {
		t.Errorf("expiring=%d want 600", expiring)
	}
	if len(buckets) != 1 || buckets[0].Remain != 600 {
		t.Errorf("buckets=%+v want 单桶 Remain=600", buckets)
	}
}

// TestCreditPackagesSkipsPointPackages 面板「积分构成」：资源点包不进逐包明细，
// 也不进 remain/size 合计。
func TestCreditPackagesSkipsPointPackages(t *testing.T) {
	c := testClient(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/v2/billing/meter/get-user-resource") {
			return nil, errors.New("wrong path: " + r.URL.Path)
		}
		return jsonResp(200, `{"code":0,"data":{"Response":{"Data":{"Accounts":[`+
			`{"PackageName":"基础","CapacityUnit":"credits","CycleCapacitySize":500,"CycleCapacityRemain":500},`+
			`{"PackageName":"Buddy AI体验版资源点包","CapacityUnit":"point","CycleCapacitySize":15000,"CycleCapacityRemain":15000},`+
			`{"PackageName":"旧包","CycleCapacitySize":100,"CycleCapacityRemain":40}`+
			`]}}}}`), nil
	})
	packs, remain, size, err := c.CreditPackages(&auth.Auth{AccessToken: "at", UID: "u1"})
	if err != nil {
		t.Fatalf("packages: %v", err)
	}
	if remain != 540 || size != 600 {
		t.Errorf("remain/size=%d/%d want 540/600", remain, size)
	}
	if len(packs) != 2 {
		t.Fatalf("packs=%+v want 2 条（资源点包不出现）", packs)
	}
	for _, p := range packs {
		if p.Name == "Buddy AI体验版资源点包" {
			t.Errorf("资源点包不应出现在积分构成里: %+v", p)
		}
	}
}

// TestGlobalSummarySkipsPointPackages 国际号 summary + 明细：资源点包不进
// 余额/总额，也不进到期分桶（明细里带 point 的行同样跳过）。
func TestGlobalSummarySkipsPointPackages(t *testing.T) {
	soon := time.Now().Add(48 * time.Hour).Format("2006-01-02 15:04:05")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/get-user-resource-summary"):
			w.Write([]byte(`{"code":0,"msg":"OK","data":{"Packages":[` +
				`{"PackageCode":"PKG-A","CycleTotalCapacity":"540","CycleRemainCapacity":"335","CycleUsedCapacity":"205","CapacityUnit":"credit"},` +
				`{"PackageCode":"PKG-P","CycleTotalCapacity":"15000","CycleRemainCapacity":"15000","CycleUsedCapacity":"0","CapacityUnit":"point","OriginUnit":"point"}` +
				`],"SubscriptionPackageName":"免费版","IsPaidUser":false}}`))
		case strings.HasSuffix(r.URL.Path, "/get-user-resource-free-packages"):
			w.Write([]byte(`{"code":0,"msg":"OK","data":{"Accounts":[` +
				`{"PackageCode":"PKG-A","PackageName":"权益赠送包","CycleCapacitySize":540,"CycleCapacityRemain":335,` +
				`"CycleEndTime":"` + soon + `","DeductionEndTime":0,"ExpiredTime":"","CapacityUnit":"credit"},` +
				`{"PackageCode":"PKG-P","PackageName":"Buddy AI体验版资源点包","CycleCapacitySize":15000,"CycleCapacityRemain":15000,` +
				`"CycleEndTime":"` + soon + `","DeductionEndTime":0,"ExpiredTime":"","CapacityUnit":"point","OriginUnit":"point"}` +
				`],"TotalCount":2}}`))
		case strings.HasSuffix(r.URL.Path, "/get-user-resource-paid-packages"):
			w.Write([]byte(`{"code":0,"msg":"OK","data":{"Accounts":[],"TotalCount":0}}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	c := &Client{HTTP: srv.Client(), BillingBaseGlobal: srv.URL, GlobalEnabled: true}
	remain, total, expiring, _, _, buckets, err := c.UserResourceSnapshot(globalAuth(), 168*time.Hour)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if remain != 335 || total != 540 {
		t.Errorf("remain/total=%d/%d want 335/540（资源点包 15000 不得计入）", remain, total)
	}
	if expiring != 335 {
		t.Errorf("expiring=%d want 335", expiring)
	}
	if len(buckets) != 1 || buckets[0].Remain != 335 {
		t.Errorf("buckets=%+v want 单桶 Remain=335", buckets)
	}
}
