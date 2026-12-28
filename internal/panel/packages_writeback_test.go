package panel

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/pool"
	"github.com/justin0406/workbuddy2api-hub/internal/upstream"
)

// TestPackagesWritesBackCNExpiryBuckets：/panel/api/packages 拿到上游权威包列表后，
// 顺手把 CN 个人号的到期桶写回池内快照（issue #450），不改动 credits。
func TestPackagesWritesBackCNExpiryBuckets(t *testing.T) {
	useRealmForTest(t)
	end := time.Now().Add(48 * time.Hour)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/billing/meter/get-user-resource" {
			t.Errorf("unexpected upstream path: %s", r.URL.Path)
		}
		_, _ = fmt.Fprintf(w, `{"code":0,"data":{"Response":{"Data":{"Accounts":[`+
			`{"PackageName":"可用包","CapacityUnit":"credits","CycleCapacitySize":300,"CycleCapacityRemain":300,"DeductionEndTime":%d}`+
			`]}}}}`, end.UnixMilli())
	}))
	t.Cleanup(srv.Close)

	up := upstream.New()
	up.HTTP, up.ChatBaseCN, up.BillingBaseCN = srv.Client(), srv.URL, srv.URL
	p := pool.New("")
	defer p.Close()
	p.Add(testRealmAuth(t, "u1", "cn"))
	p.SetCreditsSnapshot("u1", pool.CreditsSnapshot{Remain: 500, Total: 500})
	panel := New(Config{Pool: p, Upstream: up})

	rec := httptest.NewRecorder()
	panel.ServeHTTP(rec, newLoopbackRequest(http.MethodGet, "/panel/api/packages", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}
	st, _ := p.Status("u1")
	if len(st.CreditsExpiryBuckets) != 1 || st.CreditsExpiryBuckets[0].Remain != 300 {
		t.Fatalf("到期桶未回写: %+v", st.CreditsExpiryBuckets)
	}
	if st.Credits != 500 {
		t.Fatalf("packages 回写不应改动 credits: %d", st.Credits)
	}
}
