// logstore.go 面板「运行日志」的按天 JSONL 落盘、重启回填与按区间导出。
//
// 为什么需要（此前只有内存环 + 任务频道的一份 JSON 快照）：
//
//	环形缓冲每频道 500 条，对话一多就把上午的行冲掉；进程一重启全部归零。
//	于是「昨天下午那波 429 是什么时候开始的」这类问题，只能靠当时有没有人截屏。
//	事故复盘要看的是**过去几天的原始行**，这是一个纯粹的可观测性缺口。
//
// 与 reqlog 的分工（不要合并）：
//
//	reqlog      逐请求的**结构化元数据**（模型/账号/时延/结果），用于统计与筛选
//	logstore    面板三频道（chat/task/sys）的**原始文本行**，用于照着日志读事故
//
// 写入约束：
//   - 每行只走一次 write（O_APPEND 下单次 write 不与同机另一个进程的追加交错）。
//     不能用 bufio 攒批：缓冲满时一行会被拆进两次 write，与另一个进程的行交错成坏行；
//     进程被杀时缓冲里最多 48KB 也会丢，事故现场恰恰在最后几行。
//   - Append 只由 Ring 的后台 goroutine 调用（见 ring.go），不在 log 输出路径上；
//     本文件也不调 log.Printf（输出会回流进 Ring），失败只记在 err 里由面板展示。
//
// 与 Ring.SetTaskArchive 的关系：那份 JSON 只存任务频道、只存最近 500 条、跨天即丢。
// 本文件上线后由它接管回填（见 Ring.SetLogStore）；task-logs.json 保留为落盘目录
// 不可用时的兜底，不再作为主路径。
package panel

import (
	"archive/zip"
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/justin0406/workbuddy2api-hub/internal/cst"
)

const (
	// logStoreDefaultDays / logStoreDefaultMaxMB 配置缺省（与 config.example.json 对齐）。
	// maxMB 是目录内全部日志文件的总量上限（跨文件最旧优先淘汰）。
	logStoreDefaultDays  = 7
	logStoreDefaultMaxMB = 20
	// logStoreBackfillMax 回填上限（条）。环路只有 500/频道，回填更多也留不住。
	logStoreBackfillMax = 3000

	// scanRangeMaxLines / scanRangeMaxBytes 错误汇总扫描护栏：单次 ScanRange 最多
	// 交给 fn 的行数与原始字节数。日志量爆发时防止 7d 汇总把整段历史拼进内存。
	scanRangeMaxLines = 50000
	scanRangeMaxBytes = 16 << 20
)

// LogStore 面板运行日志的按天落盘存储。目录不可用时降级为纯内存，绝不阻塞主流程。
type LogStore struct {
	mu            sync.Mutex
	dir           string
	retentionDays int
	maxBytes      int64 // 目录内全部日志文件的总量上限（MiB 换算成字节）
	file          *os.File
	curPath       string // 当前打开文件路径（总量淘汰时保护）
	day           string // 当前文件对应的自然日（CST，与切天口径一致）
	written       int64  // 当前文件已写字节（单文件轮转判定用）
	total         int64  // 目录内全部日志文件总字节（跨文件上限判定用）
	totalInit     bool
	err           string // 最近一次写盘失败原因（面板可提示）
}

// NewLogStore 创建存储并做一次保留期清理。dir 为空或建目录失败时返回 nil
// （调用方据此退回纯内存行为）。retentionDays<=0 回退 7，maxMB<=0 回退 20。
func NewLogStore(dir string, retentionDays, maxMB int) *LogStore {
	if strings.TrimSpace(dir) == "" {
		return nil
	}
	if retentionDays <= 0 {
		retentionDays = logStoreDefaultDays
	}
	if maxMB <= 0 {
		maxMB = logStoreDefaultMaxMB
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	s := &LogStore{dir: dir, retentionDays: retentionDays, maxBytes: int64(maxMB) << 20}
	s.cleanup()
	return s
}

// Dir 落盘目录（导出时用于展示，测试也可断言）。
func (s *LogStore) Dir() string {
	if s == nil {
		return ""
	}
	return s.dir
}

// Error 最近一次写盘失败原因（空 = 正常）。面板 logsHandler 透出。
func (s *LogStore) Error() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}

// pathForDay 某自然日的日志文件路径。
func (s *LogStore) pathForDay(day string) string {
	return filepath.Join(s.dir, "panel-"+day+"."+logStoreExt)
}

// logStoreExt 文件扩展名（导出 ZIP 时按它挑文件）。
const logStoreExt = "jsonl"

// Append 追加一条日志；跨天自动切文件，超单文件上限时截断重开。
//
// 失败一律只记 s.err 不返回错误：日志系统不能反过来拖垮在处理的请求。
func (s *LogStore) Append(e LogEntry) {
	if s == nil || strings.TrimSpace(e.Text) == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	line, err := json.Marshal(e)
	if err != nil {
		s.err = err.Error()
		return
	}
	line = append(line, '\n')
	day := e.TS.In(cst.Loc).Format("2006-01-02")
	needRotate := s.file == nil || day != s.day
	// 单文件达到总量额度时换序号文件续写（而不是覆盖）：新文件从空开始，
	// 随后由 evictLocked 把超额的旧文件（含刚关闭的当天旧段）按最旧优先删掉。
	if !needRotate && s.maxBytes > 0 && s.written+int64(len(line)) > s.maxBytes {
		needRotate = true
	}
	if needRotate {
		s.rotateLocked(day, int64(len(line)))
		if s.file == nil {
			return
		}
	}
	if s.maxBytes > 0 {
		if !s.totalInit {
			s.recountLocked()
		}
		if s.total+int64(len(line)) > s.maxBytes {
			s.evictLocked(int64(len(line)))
		}
	}
	n, err := s.file.Write(line) // 一行一次 write，见文件头
	s.written += int64(n)
	s.total += int64(n)
	if err != nil {
		s.err = err.Error()
		return
	}
	s.err = ""
}

// rotateLocked 关闭当前文件并打开新的一天（fileName 带序号避让超限轮转）。
// lineLen 为即将写入的一行字节数，用于判断已有同日文件是否还装得下。
// 调用方必须持 s.mu。
func (s *LogStore) rotateLocked(day string, lineLen int64) {
	sameDay := s.day == day
	s.closeLocked()
	path := s.pathForDay(day)
	needNumbered := sameDay
	if !needNumbered && s.maxBytes > 0 {
		if info, statErr := os.Stat(path); statErr == nil && info.Size()+lineLen > s.maxBytes {
			needNumbered = true
		}
	}
	// 同一天里因为超限轮转出来的后续文件：panel-<day>.2.jsonl、.3.jsonl …
	if needNumbered {
		for i := 2; i < 100; i++ {
			candidate := filepath.Join(s.dir, fmt.Sprintf("panel-%s.%d.%s", day, i, logStoreExt))
			if _, statErr := os.Stat(candidate); os.IsNotExist(statErr) {
				path = candidate
				break
			}
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		s.err = err.Error()
		s.day = ""
		s.curPath = ""
		return
	}
	// 续写已有文件时把既有大小算进上限，否则重启后同一天的文件会长到两倍。
	if info, statErr := f.Stat(); statErr == nil {
		s.written = info.Size()
	} else {
		s.written = 0
	}
	s.file = f
	s.day = day
	s.curPath = path
}

// closeLocked 关闭当前文件。调用方必须持 s.mu。
func (s *LogStore) closeLocked() {
	if s.file != nil {
		_ = s.file.Close()
		s.file = nil
	}
	s.curPath = ""
}

// Close 关闭当前文件（进程退出时，在 Ring.Flush 之后调用）。
func (s *LogStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeLocked()
	return nil
}

// files 返回目录内的日志文件，按「日期升序、同日序号升序」排列（最旧在前）。
func (s *LogStore) files() []string {
	infos := s.scanFiles()
	out := make([]string, len(infos))
	for i, f := range infos {
		out[i] = f.path
	}
	return out
}

// dayOfFile 从文件名取自然日（panel-2026-11-09.jsonl / panel-2026-11-09.2.jsonl）。
func dayOfFile(path string) string {
	base := strings.TrimSuffix(filepath.Base(path), "."+logStoreExt)
	base = strings.TrimPrefix(base, "panel-")
	if len(base) < 10 {
		return ""
	}
	return base[:10]
}

// Backfill 读最近的文件，按时间升序返回最多 limit 条（limit<=0 回退上限）。
//
// 从**最新**的文件倒着读、读够就停：回填的目的是「重启后还能看到最近的日志」，
// 不是重建全部历史。读失败的文件跳过（一个坏文件不该让面板日志整页空掉）。
func (s *LogStore) Backfill(limit int) []LogEntry {
	if s == nil {
		return nil
	}
	if limit <= 0 || limit > logStoreBackfillMax {
		limit = logStoreBackfillMax
	}
	files := s.files()

	var out []LogEntry
	for i := len(files) - 1; i >= 0 && len(out) < limit; i-- {
		// 只从文件尾部按块回读，凑够 need 条就停：回填耗时与文件大小解耦，
		// 不会像旧实现那样把 20–50MB 的当日文件整份解码进内存再丢掉 97%。
		chunk, _ := tailReadLogFile(files[i], limit-len(out))
		// 从最新文件往前拼，插到前面保持全局升序。
		out = append(chunk, out...)
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

// tailReadLogFile 从文件尾部向前按块回读，返回按时间升序排列的最近至多 want 条
// 有效日志（跳过坏行/空行），并返回读取的原始字节数（测试用）。
//
// 每次把窗口翻倍重读尾部，直到攒够 want 条或覆盖整个文件；总读取字节数不超过
// 最终窗口的 2 倍（≤ 2×文件大小），正常只需读取尾部几十 KB。
func tailReadLogFile(path string, want int) ([]LogEntry, int64) {
	if want <= 0 {
		return nil, 0
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || info.Size() <= 0 {
		return nil, 0
	}
	size := info.Size()
	var bytesRead int64
	window := int64(64 << 10)
	for {
		if window > size {
			window = size
		}
		offset := size - window
		buf := make([]byte, window)
		if _, err := f.ReadAt(buf, offset); err != nil && err != io.EOF {
			return nil, bytesRead
		}
		bytesRead += window
		// offset>0 时缓冲首行可能是半行：从第一个换行之后开始解析。
		if offset > 0 {
			if idx := bytes.IndexByte(buf, '\n'); idx >= 0 {
				buf = buf[idx+1:]
			} else {
				buf = nil
			}
		}
		lines := bytes.Split(buf, []byte{'\n'})
		rev := make([]LogEntry, 0, want)
		for i := len(lines) - 1; i >= 0 && len(rev) < want; i-- {
			line := bytes.TrimSpace(lines[i])
			if len(line) == 0 {
				continue
			}
			var e LogEntry
			if json.Unmarshal(line, &e) != nil || e.Text == "" {
				continue
			}
			rev = append(rev, e)
		}
		if len(rev) >= want || offset == 0 {
			// rev 是倒序收集的，翻回升序。
			for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
				rev[i], rev[j] = rev[j], rev[i]
			}
			return rev, bytesRead
		}
		window *= 2
	}
}

// ScanRange 按时间升序把 [from, to] 内的日志行交给 fn（流式，只解析 ts/ch/text）。
// 返回交给 fn 的行数。读不了的文件与坏行跳过（与 Backfill 同口径：一个坏文件不该
// 让整页空掉）。按文件名里的日期先跳过区间外的文件，行内再按 TS 精确裁剪。
func (s *LogStore) ScanRange(from, to time.Time, fn func(LogEntry)) int {
	n, _ := s.ScanRangeCapped(from, to, 0, fn)
	return n
}

// ScanRangeCapped 同 ScanRange，但单次最多交给 fn maxLines 行（<=0 用默认护栏）
// 且最多读 scanRangeMaxBytes 原始字节；超限提前截断并返回 truncated=true。
// 返回交给 fn 的行数。这是错误汇总 7d 窗口的内存护栏。
func (s *LogStore) ScanRangeCapped(from, to time.Time, maxLines int, fn func(LogEntry)) (int, bool) {
	if s == nil {
		return 0, false
	}
	if maxLines <= 0 {
		maxLines = scanRangeMaxLines
	}
	n := 0
	var bytesRead int64
	for _, path := range s.files() {
		day := dayOfFile(path)
		if day == "" {
			continue
		}
		fileDay, err := time.ParseInLocation("2006-01-02", day, cst.Loc)
		if err != nil {
			continue
		}
		if fileDay.AddDate(0, 0, 1).Before(from) || fileDay.After(to) {
			continue
		}
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			bytesRead += int64(len(line))
			var e LogEntry
			if json.Unmarshal([]byte(line), &e) != nil || e.Text == "" {
				continue
			}
			if e.TS.Before(from) || e.TS.After(to) {
				continue
			}
			if n >= maxLines || bytesRead > scanRangeMaxBytes {
				f.Close()
				return n, true
			}
			fn(e)
			n++
		}
		f.Close()
	}
	return n, false
}

// OldestDay 最早一个落盘文件对应的自然日（零点，CST）。没有文件时 ok=false。
// 面板错误汇总用它判断窗口是否被保留期截断、上一窗口是否有完整数据。
func (s *LogStore) OldestDay() (time.Time, bool) {
	if s == nil {
		return time.Time{}, false
	}
	for _, path := range s.files() {
		day := dayOfFile(path)
		if day == "" {
			continue
		}
		if t, err := time.ParseInLocation("2006-01-02", day, cst.Loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// readLogFile 读一个 JSONL 文件，跳过坏行。
func readLogFile(path string) []LogEntry {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []LogEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e LogEntry
		if json.Unmarshal([]byte(line), &e) != nil || e.Text == "" {
			continue
		}
		out = append(out, e)
	}
	return out
}

// Export 把 [from, to] 区间内的日志打成 ZIP 写到 w，返回写入的文件数。
//
// 按天选文件（文件名即日期），再按行内的 TS 精确裁剪——这样跨天区间不会带进
// 区间外的行，且不必把全部历史读进内存两遍（每行独立判定，直接流式写 zip）。
func (s *LogStore) Export(w *os.File, from, to time.Time) (int, error) {
	if s == nil {
		return 0, fmt.Errorf("日志落盘未启用")
	}
	zw := zip.NewWriter(w)
	written := 0
	for _, path := range s.files() {
		day := dayOfFile(path)
		if day == "" {
			continue
		}
		fileDay, err := time.ParseInLocation("2006-01-02", day, cst.Loc)
		if err != nil {
			continue
		}
		// 快速跳过完全落在区间外的日子（一天一个文件，含超限轮转的序号文件）。
		if fileDay.AddDate(0, 0, 1).Before(from) || fileDay.After(to) {
			continue
		}
		if err := copyFilteredToZip(zw, path, filepath.Base(path), from, to); err != nil {
			_ = zw.Close()
			return written, err
		}
		written++
	}
	if err := zw.Close(); err != nil {
		return written, err
	}
	return written, nil
}

// copyFilteredToZip 把一个日志文件里落在区间内的行写进 zip。
func copyFilteredToZip(zw *zip.Writer, path, name string, from, to time.Time) error {
	src, err := os.Open(path)
	if err != nil {
		return nil // 单个文件读不了不拖累整体导出
	}
	defer src.Close()
	dst, err := zw.Create(name)
	if err != nil {
		return err
	}
	sc := bufio.NewScanner(src)
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	bw := bufio.NewWriterSize(dst, 64<<10)
	defer bw.Flush()
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var probe struct {
			TS time.Time `json:"ts"`
		}
		// 只解析 ts：整行反序列化再重排是白费（一行最多几 KB，但一天上万行）。
		if json.Unmarshal(line, &probe) != nil {
			continue
		}
		if probe.TS.Before(from) || probe.TS.After(to) {
			continue
		}
		if _, err := bw.Write(line); err != nil {
			return err
		}
		if err := bw.WriteByte('\n'); err != nil {
			return err
		}
	}
	return nil
}

// cleanup 删除保留期之外的文件（启动时跑一次），并把目录总量压回上限内。
func (s *LogStore) cleanup() {
	cutoff := cst.Now().AddDate(0, 0, -s.retentionDays).Format("2006-01-02")
	for _, f := range s.scanFiles() {
		// 文件名为空（畸形名）不删：宁可留着让人自己看，也不误删别人的文件。
		if f.day == "" || f.day >= cutoff {
			continue
		}
		_ = os.Remove(f.path)
	}
	s.recountLocked()
	s.evictLocked(0)
}

// logFileInfo 目录内一个日志文件的排序/大小信息。
type logFileInfo struct {
	path string
	day  string
	seq  int // 0 = panel-<day>.jsonl，n = panel-<day>.<n>.jsonl
	size int64
}

// parseLogFileName 解析 panel-<day>[.seq].jsonl；畸形名返回 ok=false。
func parseLogFileName(name string) (day string, seq int, ok bool) {
	if !strings.HasPrefix(name, "panel-") || !strings.HasSuffix(name, "."+logStoreExt) {
		return "", 0, false
	}
	base := strings.TrimSuffix(strings.TrimPrefix(name, "panel-"), "."+logStoreExt)
	if len(base) < 10 {
		return "", 0, false
	}
	day = base[:10]
	if len(base) == 10 {
		return day, 0, true
	}
	if base[10] != '.' {
		return "", 0, false
	}
	n := 0
	for _, c := range base[11:] {
		if c < '0' || c > '9' {
			return "", 0, false
		}
		n = n*10 + int(c-'0')
	}
	if n < 2 {
		return "", 0, false
	}
	return day, n, true
}

// scanFiles 返回目录内全部日志文件（按「日期升序、同日序号升序」= 最旧在前）。
func (s *LogStore) scanFiles() []logFileInfo {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil
	}
	out := make([]logFileInfo, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasPrefix(name, "panel-") || !strings.HasSuffix(name, "."+logStoreExt) {
			continue
		}
		day, seq, ok := parseLogFileName(name)
		if !ok {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		out = append(out, logFileInfo{path: filepath.Join(s.dir, name), day: day, seq: seq, size: info.Size()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].day != out[j].day {
			return out[i].day < out[j].day
		}
		return out[i].seq < out[j].seq
	})
	return out
}

// recountLocked 重新统计目录总字节。调用方必须持 s.mu（或独占初始化阶段）。
func (s *LogStore) recountLocked() {
	var total int64
	for _, f := range s.scanFiles() {
		total += f.size
	}
	s.total = total
	s.totalInit = true
}

// evictLocked 按「最旧文件优先」删除，直到 total+reserve <= maxBytes。
// 当前正在写的文件永不删除（reserve 用于给即将写入的行留额度）。
// 调用方必须持 s.mu。
func (s *LogStore) evictLocked(reserve int64) {
	if s.maxBytes <= 0 {
		return
	}
	files := s.scanFiles()
	var total int64
	for _, f := range files {
		total += f.size
	}
	for _, f := range files {
		if total+reserve <= s.maxBytes {
			break
		}
		if s.curPath != "" && f.path == s.curPath {
			continue
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
		}
	}
	s.total = total
	s.totalInit = true
}
