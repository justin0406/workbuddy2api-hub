package ratelimit

import (
	"fmt"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
)

// quotaOf 从策略里取出 (realm, model) 作用域下 uid 的账号例外配额；不存在返回 -1。
func quotaOf(p Policy, realm, model, uid string) int64 {
	want := NormalizeOverride(ModelLimit{Realm: realm, Model: model})
	for _, o := range p.Overrides {
		if !sameScope(o, want) {
			continue
		}
		for _, ov := range o.AccountOverrides {
			if ov.UID == uid {
				return ov.Token
			}
		}
	}
	return -1
}

func hasOverrideModel(p Policy, model string) bool {
	for _, o := range p.Overrides {
		if o.Model == model {
			return true
		}
	}
	return false
}

// TestSetAccountQuotaConcurrentNoLostUpdate 账号配额例外与 Upsert 并发时不能互相覆盖。
//
// SetAccountQuota 此前是「Policy() 读一份 → 改 → Save 落盘」，全程不持 writeMu：
// 两个并发的面板请求各自带着旧快照改同一条 override，后写者把前者的账号例外抹掉。
// 现在它走 mutate（持 writeMu 的读-改-写），与 Upsert 排成一列。
func TestSetAccountQuotaConcurrentNoLostUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.json")
	tr := NewTracker(TrackerConfig{Path: path, Deps: switchDeps()})

	const (
		quotaWriters  = 8
		quotaLoops    = 40
		upsertWriters = 8
		upsertLoops   = 40
	)

	var wg sync.WaitGroup
	// 同一 (cn, quota-model) 作用域下，8 个不同 uid 各自写配额：必须全部留下。
	for i := 0; i < quotaWriters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			uid := fmt.Sprintf("u-%02d", i)
			for n := 0; n < quotaLoops; n++ {
				if _, err := tr.SetAccountQuota("cn", "quota-model", uid, int64(1000+i*10+n)); err != nil {
					t.Errorf("SetAccountQuota(%s): %v", uid, err)
					return
				}
			}
		}(i)
	}
	// 与上面完全不相交的作用域：Upsert 走同一条 RMW 通道，不能把别人的账号例外带走。
	for i := 0; i < upsertWriters; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			model := fmt.Sprintf("up-%02d", i)
			for n := 0; n < upsertLoops; n++ {
				if _, err := tr.Upsert(ModelLimit{
					Realm: "cn", Model: model,
					Source: SourceManual, TokenQuotaPerAccount: int64(100 + n),
				}); err != nil {
					t.Errorf("Upsert(%s): %v", model, err)
					return
				}
			}
		}(i)
	}
	wg.Wait()

	mem := tr.Policy()
	disk, err := LoadPolicy(path)
	if err != nil {
		t.Fatalf("并发写后策略文件不可解析: %v", err)
	}

	for i := 0; i < quotaWriters; i++ {
		uid := fmt.Sprintf("u-%02d", i)
		want := int64(1000 + i*10 + quotaLoops - 1)
		if got := quotaOf(mem, "cn", "quota-model", uid); got != want {
			t.Fatalf("内存丢了 %s 的配额例外：got %d want %d", uid, got, want)
		}
		if got := quotaOf(disk, "cn", "quota-model", uid); got != want {
			t.Fatalf("磁盘丢了 %s 的配额例外（落盘顺序与内存发布顺序相反）：got %d want %d", uid, got, want)
		}
	}
	for i := 0; i < upsertWriters; i++ {
		model := fmt.Sprintf("up-%02d", i)
		if !hasOverrideModel(mem, model) {
			t.Fatalf("内存丢了并发 Upsert 的 %s", model)
		}
		if !hasOverrideModel(disk, model) {
			t.Fatalf("磁盘丢了并发 Upsert 的 %s", model)
		}
	}
}

// TestSetAccountQuotaSaveDiskMatchesMemory 三条写通道（SetAccountQuota / Upsert /
// 整份 Save）并发时：不能有 DATA RACE，且静默后磁盘必须等于内存。
//
// Save 是「整份覆盖」语义，并发下允许覆盖别人的改动（调用方自己选的策略）；
// 但它与 RMW 现在共用 writeMu，所以「写盘 + 发布内存」是一段临界区——静默后磁盘
// 不可能停在比内存更旧的那一版。
func TestSetAccountQuotaSaveDiskMatchesMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "limits.json")
	tr := NewTracker(TrackerConfig{Path: path, Deps: switchDeps()})

	const loops = 60
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < loops; n++ {
				if _, err := tr.SetAccountQuota("cn", "m1", fmt.Sprintf("u-%d", i), int64(1+n)); err != nil {
					t.Errorf("SetAccountQuota: %v", err)
					return
				}
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < loops; n++ {
				if _, err := tr.Upsert(ModelLimit{
					Realm: "cn", Model: fmt.Sprintf("s-%d", i),
					Source: SourceManual, TokenQuotaPerAccount: int64(10 + n),
				}); err != nil {
					t.Errorf("Upsert: %v", err)
					return
				}
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < loops; n++ {
				// 整份覆盖（面板「保存整份策略」路径）。
				if _, err := tr.Save(tr.Policy()); err != nil {
					t.Errorf("Save: %v", err)
					return
				}
			}
		}(i)
	}
	wg.Wait()

	// 最后一次写入必须是权威：先写内存，再看盘。
	if _, err := tr.SetAccountQuota("cn", "final", "u-final", 4242); err != nil {
		t.Fatalf("最后一次写入失败: %v", err)
	}
	mem := tr.Policy()
	disk, err := LoadPolicy(path)
	if err != nil {
		t.Fatalf("并发写后策略文件不可解析: %v", err)
	}
	if got := quotaOf(disk, "cn", "final", "u-final"); got != 4242 {
		t.Fatalf("磁盘没有反映最后一次写入：got %d want 4242（磁盘停在旧版本）", got)
	}
	if got := quotaOf(mem, "cn", "final", "u-final"); got != 4242 {
		t.Fatalf("内存没有反映最后一次写入：got %d want 4242", got)
	}

	// 磁盘与内存必须逐字段一致（UpdatedAt 由 saveLocked 一次赋值后同时写盘与发布，两侧相同）。
	// 两侧都过一遍 LoadPolicy 的归一化口径：磁盘侧读到的是已展开默认值的形式，
	// 内存侧保留的是 NormalizeOverride 的原始形态，两者只有归一化后才可比。
	if !reflect.DeepEqual(loadShape(mem), loadShape(disk)) {
		t.Fatalf("静默后磁盘与内存不一致：\n内存=%+v\n磁盘=%+v", mem, disk)
	}
}

// loadShape 把策略折成 LoadPolicy 读到的那份形态（逐条 Normalize 展开默认值），
// 让「内存里的策略」与「从盘上读回来的策略」能直接比较。
func loadShape(p Policy) Policy {
	out := clonePolicy(p)
	out.Default = Normalize(out.Default)
	for i := range out.Overrides {
		out.Overrides[i] = Normalize(out.Overrides[i])
	}
	return out
}
