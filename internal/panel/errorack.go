// errorack.go 错误汇总「确认」状态的持久化存储。
//
// 为什么放服务端而不是 localStorage：
//   - 换浏览器/清缓存确认状态就丢；
//   - 全局时间戳只能整表确认，没法单行确认、也没法取消确认。
//
// 语义：确认 = 我已知晓，直到这条错误再次发生前不再提醒。key → 确认时刻（unix 秒），
// 明细行 last_unix <= acked_unix 即已确认；新的一次发生 last_unix 更大，自动回到未确认。
// 文件格式 {"<key>": <acked_unix>}；落盘统一走 safefile（fsync + .bak 回退，0600），
// 与全仓其它状态文件同一口径（旧的 tmp+rename 无 fsync，掉电可能留空文件）。
package panel

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/safefile"
)

// errorAckRetention 确认条目的保留期：超过后清理，避免文件无界增长。
const errorAckRetention = 30 * 24 * time.Hour

// ErrorAckStore 错误汇总确认状态（并发安全，读多写少）。
type ErrorAckStore struct {
	mu   sync.Mutex
	path string
	m    map[string]int64
	err  string
}

// NewErrorAckStore 读取确认状态文件（不存在/损坏 = 从空表开始，不报错）；path 为空 = 仅内存。
func NewErrorAckStore(path string) *ErrorAckStore {
	s := &ErrorAckStore{path: path, m: map[string]int64{}}
	if path == "" {
		return s
	}
	// safefile.Read：剥 BOM，正文损坏时回退 .bak（与其它状态文件同口径）。
	raw, err := safefile.Read(path, nil)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.err = "确认状态文件损坏，已从空表开始: " + err.Error()
		}
		return s
	}
	var m map[string]int64
	if err := json.Unmarshal(raw, &m); err != nil {
		s.err = "确认状态文件损坏，已从空表开始: " + err.Error()
		return s
	}
	if m != nil {
		s.m = m
	}
	return s
}

// Ack 把 keys 记为「现在已确认」。写盘失败时内存态仍生效并记录 err。
func (s *ErrorAckStore) Ack(keys []string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts := at.Unix()
	for _, k := range keys {
		if k != "" {
			s.m[k] = ts
		}
	}
	return s.saveLocked(at)
}

// Unack 取消确认。
func (s *ErrorAckStore) Unack(keys []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		delete(s.m, k)
	}
	return s.saveLocked(time.Now())
}

// Get 返回 key 的确认时刻（unix 秒；0 = 未确认）。
func (s *ErrorAckStore) Get(key string) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[key]
}

// Count 当前已确认条目数（面板展示）。
func (s *ErrorAckStore) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.m)
}

// Error 最近一次读/写失败原因（空 = 正常）。
func (s *ErrorAckStore) Error() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// saveLocked 清理过期条目并原子写盘。调用方必须持 s.mu。
func (s *ErrorAckStore) saveLocked(now time.Time) error {
	cutoff := now.Add(-errorAckRetention).Unix()
	for k, at := range s.m {
		if at < cutoff {
			delete(s.m, k)
		}
	}
	if s.path == "" {
		s.err = ""
		return nil
	}
	raw, err := json.Marshal(s.m)
	if err != nil {
		s.err = err.Error()
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		s.err = err.Error()
		return err
	}
	// safefile.WriteKeep：临时文件 fsync 后 rename，并把上一份好内容留成 .bak。
	if err := safefile.WriteKeep(s.path, raw, 0o600); err != nil {
		s.err = err.Error()
		return err
	}
	s.err = ""
	return nil
}
