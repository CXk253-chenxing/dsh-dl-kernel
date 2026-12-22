package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// Config 是引擎级配置（M1）。
type Config struct {
	MaxConcurrent  int      // 同时下载的任务数；<=0 表示不限制
	GlobalRate     int64    // 全局限速（字节/秒），0 不限
	HostLimit      int      // 每个 host 的最大连接数，<=0 用默认 32
	MirrorPrefixes []string // AutoMirror 的镜像前缀（如 https://gh-proxy.com/）
	OverseasHosts  []string // AutoProxy 模式下走代理的域名后缀（空 = DefaultOverseasHosts）
	ED2KServers    []string // 默认 ED2K 服务器列表
	DefaultDir     string   // 任务未指定 Dir 时的默认下载目录（空 = "."）
}

// Engine 是内核的入口：管理任务、事件与状态目录。
type Engine struct {
	mu             sync.Mutex
	tasks          map[string]*taskState
	stateDir       string
	emit           func(Event)
	globalLim      *Limiter
	maxConcurrent  int
	hostLimit      int
	mirrorPrefixes []string
	overseasHosts  []string
	ed2kServers    []string
	defaultDir     string
	btGlobal       *rate.Limiter

	hostSemMu sync.Mutex
	hostSems  map[string]chan struct{}

	nameMu   sync.Mutex
	reserved map[string]string // targetPath → taskID（防止并发任务选到同一文件名）
}

type taskState struct {
	mu          sync.Mutex
	task        Task
	cancel      context.CancelFunc
	doneCh      chan struct{}
	limiter     *Limiter
	done        int64 // 访问需持有 mu
	paused      bool
	canceled    bool
	started     bool          // 是否已启动 goroutine（队列调度用）
	expandUntil time.Time     // 429 后暂停慢启动扩张的时间
	expand      chan struct{} // 慢启动：收到首批数据即触发扩张
	client      *http.Client
}

// New 创建引擎（无队列/限速配置），并加载历史任务。
func New(stateDir string, emit func(Event)) *Engine {
	return NewWithConfig(stateDir, Config{}, emit)
}

// NewWithConfig 创建带配置的引擎并加载历史任务（未完成任务恢复为 paused）。
func NewWithConfig(stateDir string, cfg Config, emit func(Event)) *Engine {
	if emit == nil {
		emit = func(Event) {}
	}
	e := &Engine{tasks: map[string]*taskState{}, stateDir: stateDir, emit: emit,
		maxConcurrent: cfg.MaxConcurrent, hostLimit: cfg.HostLimit, mirrorPrefixes: cfg.MirrorPrefixes,
		overseasHosts: cfg.OverseasHosts, ed2kServers: cfg.ED2KServers, defaultDir: cfg.DefaultDir}
	if e.hostLimit <= 0 {
		e.hostLimit = 32
	}
	e.hostSems = map[string]chan struct{}{}
	e.reserved = map[string]string{}
	e.globalLim = NewLimiter(cfg.GlobalRate)
	if cfg.GlobalRate > 0 {
		burst := cfg.GlobalRate / 4
		if burst < 64<<10 {
			burst = 64 << 10
		}
		e.btGlobal = rate.NewLimiter(rate.Limit(cfg.GlobalRate), int(burst))
	}
	_ = os.MkdirAll(e.stateDir, 0o755)
	e.loadStates()
	return e
}

// HostLimit 返回每主机连接上限。
func (e *Engine) HostLimit() int { return e.hostLimit }

// DefaultDir 返回任务未指定 Dir 时使用的默认下载目录。
func (e *Engine) DefaultDir() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.defaultDir
}

// SetDefaultDir 修改任务未指定 Dir 时使用的默认下载目录（空 = 沿用 "."）。
func (e *Engine) SetDefaultDir(dir string) {
	e.mu.Lock()
	e.defaultDir = dir
	e.mu.Unlock()
}

// GlobalLimiter 返回全局限速器。
func (e *Engine) GlobalLimiter() *Limiter { return e.globalLim }

func (e *Engine) taskFile(id string) string {
	return filepath.Join(e.stateDir, id+".json")
}

func (e *Engine) loadStates() {
	entries, err := os.ReadDir(e.stateDir)
	if err != nil {
		return
	}
	for _, ent := range entries {
		if ent.IsDir() || filepath.Ext(ent.Name()) != ".json" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(e.stateDir, ent.Name()))
		if err != nil {
			continue
		}
		var t Task
		if json.Unmarshal(raw, &t) != nil || t.ID == "" {
			continue
		}
		if t.Status == StatusDownloading || t.Status == StatusQueued || t.Status == StatusPaused {
			t.Status = StatusPaused
		}
		done := int64(0)
		for _, s := range t.Segments {
			done += s.Done
		}
		if done == 0 && t.Downloaded > 0 {
			done = t.Downloaded
		}
		if done == 0 && t.Status == StatusCompleted {
			done = t.Total
		}
		e.tasks[t.ID] = &taskState{task: t, doneCh: make(chan struct{}), limiter: NewLimiter(t.Options.SpeedLimit), done: done}
	}
}

func (e *Engine) saveState(ts *taskState) {
	ts.mu.Lock()
	ts.task.Downloaded = ts.done
	t := ts.task
	ts.mu.Unlock()
	raw, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return
	}
	tmp := e.taskFile(t.ID) + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, e.taskFile(t.ID))
}

func newID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "dl_" + hex.EncodeToString(b)
}

func (e *Engine) get(id string) *taskState {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tasks[id]
}

// List 返回任务快照。
func (e *Engine) List() []Task {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]Task, 0, len(e.tasks))
	for _, ts := range e.tasks {
		ts.mu.Lock()
		out = append(out, ts.task)
		ts.mu.Unlock()
	}
	return out
}

func (e *Engine) emitEvent(ev Event) {
	select {
	case <-time.After(10 * time.Millisecond):
	default:
	}
	e.emit(ev)
}

// Add 创建任务并立即开始下载。
func (e *Engine) Add(url string, opts Options) (*Task, error) {
	if url == "" {
		return nil, fmt.Errorf("empty url")
	}
	if opts.Dir == "" {
		opts.Dir = e.DefaultDir()
	}
	opts = normalizeOptions(opts)
	// 文件名只能是纯文件名：拒绝路径分隔符与 ..（防止写到 dir 之外）。
	if opts.Name != "" && sanitizeName(opts.Name) != opts.Name {
		return nil, fmt.Errorf("invalid file name %q: must be a plain file name (no path separators or ..)", opts.Name)
	}
	ts := &taskState{
		task: Task{
			ID: newID(), URL: url, Dir: opts.Dir, Name: opts.Name,
			Status: StatusQueued, Options: opts, CreatedAt: time.Now(),
		},
		doneCh:  make(chan struct{}),
		limiter: NewLimiter(opts.SpeedLimit),
	}
	e.mu.Lock()
	e.tasks[ts.task.ID] = ts
	e.mu.Unlock()
	if e.maxConcurrent > 0 {
		e.schedule()
	} else {
		e.startTask(ts)
	}
	t := ts.task
	return &t, nil
}

// schedule 按优先级从 queued 任务中启动，直到 MaxConcurrent。
func (e *Engine) schedule() {
	e.mu.Lock()
	if e.maxConcurrent <= 0 {
		e.mu.Unlock()
		return
	}
	running := 0
	var waiting []*taskState
	for _, ts := range e.tasks {
		ts.mu.Lock()
		if ts.started {
			running++
		} else if ts.task.Status == StatusQueued {
			waiting = append(waiting, ts)
		}
		ts.mu.Unlock()
	}
	for _, ts := range waiting {
		_ = ts
	}
	if len(waiting) > 0 {
		sortTasks(waiting)
	}
	for _, ts := range waiting {
		if running >= e.maxConcurrent {
			break
		}
		ts.mu.Lock()
		ts.started = true
		ts.mu.Unlock()
		running++
		e.startTask(ts)
	}
	e.mu.Unlock()
}

func sortTasks(list []*taskState) {
	sort.Slice(list, func(i, j int) bool {
		pi := list[i].task.Options.Priority
		pj := list[j].task.Options.Priority
		if pi != pj {
			return pi > pj
		}
		return list[i].task.CreatedAt.Before(list[j].task.CreatedAt)
	})
}

// startTask 启动一次运行；每次运行有独立的 doneCh。
func (e *Engine) startTask(ts *taskState) {
	ts.mu.Lock()
	ts.started = true
	doneCh := make(chan struct{})
	ts.doneCh = doneCh
	var ctx context.Context
	var cancel context.CancelFunc
	if ms := ts.task.Options.TimeoutMs; ms > 0 {
		ctx, cancel = context.WithTimeout(context.Background(), time.Duration(ms)*time.Millisecond)
	} else {
		ctx, cancel = context.WithCancel(context.Background())
	}
	ts.cancel = cancel
	ts.task.Status = StatusDownloading
	if ts.task.StartedAt == nil {
		now := time.Now()
		ts.task.StartedAt = &now
	}
	ts.mu.Unlock()
	go e.run(ts, ctx, cancel, doneCh)
}

func normalizeOptions(o Options) Options {
	if o.Connections <= 0 {
		o.Connections = 8
	}
	if o.MinSegmentSize <= 0 {
		o.MinSegmentSize = 1 << 20 // 1 MiB
	}
	if o.Retries < 0 {
		o.Retries = 0
	}
	if o.Dir == "" {
		o.Dir = "."
	}
	return o
}

func (e *Engine) run(ts *taskState, ctx context.Context, cancel context.CancelFunc, doneCh chan struct{}) {
	e.saveState(ts)

	err := e.download(ctx, ts)
	if err != nil && errors.Is(err, context.DeadlineExceeded) {
		err = fmt.Errorf("timeout after %dms", ts.task.Options.TimeoutMs)
	}

	ts.mu.Lock()
	cancel()
	switch {
	case err == nil:
		ts.task.Status = StatusCompleted
		ts.task.Error = ""
	case ts.paused:
		ts.task.Status = StatusPaused
	case ts.canceled:
		ts.task.Status = StatusCanceled
	default:
		ts.task.Status = StatusFailed
		ts.task.Error = err.Error()
	}
	finished := time.Now()
	if ts.task.Status == StatusCompleted {
		ts.task.CompletedAt = &finished
	}
	id, status, errText := ts.task.ID, ts.task.Status, ts.task.Error
	cleanup := status == StatusFailed && ts.task.Options.CleanupOnFailure
	cleanupPath := filepath.Join(ts.task.Dir, ts.task.Name+".part")
	if cleanup {
		// 在 close(doneCh) 之前清理，避免 Wait 返回后还看得到 .part 的竞态
		_ = os.Remove(cleanupPath)
		ts.task.Segments = nil
		ts.task.Downloaded = 0
		ts.done = 0
	}
	ts.started = false
	close(doneCh)
	ts.mu.Unlock()
	e.saveState(ts)
	e.emitEvent(Event{Type: "state", ID: id, Status: status, Error: errText})
	go e.schedule()
}

// Pause 暂停任务（保留已下载数据）。已结束的任务返回错误；已暂停则幂等。
func (e *Engine) Pause(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	switch ts.task.Status {
	case StatusCompleted, StatusFailed, StatusCanceled:
		st := ts.task.Status
		ts.mu.Unlock()
		return fmt.Errorf("task %s status is %s, cannot pause", id, st)
	case StatusPaused:
		ts.mu.Unlock()
		return nil
	case StatusQueued:
		// 排队中还没起 goroutine：直接记为暂停
		ts.paused = true
		ts.task.Status = StatusPaused
		ts.mu.Unlock()
		e.saveState(ts)
		e.emitEvent(Event{Type: "state", ID: id, Status: StatusPaused})
		return nil
	}
	ts.paused = true
	cancel := ts.cancel
	ts.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// Cancel 取消任务：保留 .part；已结束的任务返回错误；已暂停/排队中的直接置为已取消。
func (e *Engine) Cancel(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	switch ts.task.Status {
	case StatusCompleted, StatusFailed:
		st := ts.task.Status
		ts.mu.Unlock()
		return fmt.Errorf("task %s status is %s, cannot cancel", id, st)
	case StatusCanceled:
		ts.mu.Unlock()
		return nil
	case StatusPaused, StatusQueued:
		ts.canceled = true
		ts.paused = false
		ts.task.Status = StatusCanceled
		ts.mu.Unlock()
		e.saveState(ts)
		e.emitEvent(Event{Type: "state", ID: id, Status: StatusCanceled})
		go e.schedule()
		return nil
	}
	ts.canceled = true
	cancel := ts.cancel
	ts.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return nil
}

// Resume 从暂停处继续。
func (e *Engine) Resume(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	if ts.task.Status != StatusPaused && ts.task.Status != StatusFailed && ts.task.Status != StatusQueued {
		ts.mu.Unlock()
		return fmt.Errorf("task %s status is %s", id, ts.task.Status)
	}
	ts.paused = false
	ts.canceled = false
	ts.task.Status = StatusQueued
	ts.mu.Unlock()
	if e.maxConcurrent > 0 {
		e.schedule()
	} else {
		e.startTask(ts)
	}
	return nil
}

// Wait 阻塞直到任务进入终态（或暂停）。队列里的任务会等待其开始；
// 因为每次运行都会换一个 doneCh，这里循环读取并轮询兜底。
func (e *Engine) Wait(ctx context.Context, id string) (*Task, error) {
	ts := e.get(id)
	if ts == nil {
		return nil, fmt.Errorf("task %s not found", id)
	}
	for {
		ts.mu.Lock()
		st := ts.task.Status
		doneCh := ts.doneCh
		t := ts.task
		ts.mu.Unlock()
		switch st {
		case StatusCompleted, StatusFailed, StatusCanceled, StatusPaused:
			return &t, nil
		}
		select {
		case <-doneCh:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}

// ResumeAll 恢复所有暂停的任务（serve --resume 用）。
func (e *Engine) ResumeAll() {
	e.mu.Lock()
	ids := make([]string, 0)
	for id, ts := range e.tasks {
		ts.mu.Lock()
		if ts.task.Status == StatusPaused || ts.task.Status == StatusQueued {
			ids = append(ids, id)
		}
		ts.mu.Unlock()
	}
	e.mu.Unlock()
	for _, id := range ids {
		_ = e.Resume(id)
	}
}

// acquireHostSlot 取得某个 host 的连接槽位（每主机连接上限）；返回的 release 必须在请求结束时调用。
func (e *Engine) acquireHostSlot(host string) func() {
	e.hostSemMu.Lock()
	ch, ok := e.hostSems[host]
	if !ok {
		ch = make(chan struct{}, e.hostLimit)
		e.hostSems[host] = ch
	}
	e.hostSemMu.Unlock()
	ch <- struct{}{}
	return func() { <-ch }
}

// TaskView 是给列表接口用的：Task + 运行期进度。
type TaskView struct {
	Task
	Done int64 `json:"done"`
}

// ListViews 返回带运行期进度（done）的任务列表。
func (e *Engine) ListViews() []TaskView {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]TaskView, 0, len(e.tasks))
	for _, ts := range e.tasks {
		ts.mu.Lock()
		done := ts.done
		if done == 0 && ts.task.Status == StatusCompleted {
			done = ts.task.Total
		}
		out = append(out, TaskView{Task: ts.task, Done: done})
		ts.mu.Unlock()
	}
	return out
}

// Retry 把 failed/canceled/paused 的任务重新排队（清空错误）。
func (e *Engine) Retry(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	switch ts.task.Status {
	case StatusFailed, StatusCanceled, StatusPaused, StatusQueued:
	default:
		st := ts.task.Status
		ts.mu.Unlock()
		return fmt.Errorf("task %s status is %s", id, st)
	}
	ts.task.Status = StatusQueued
	ts.task.Error = ""
	ts.paused = false
	ts.canceled = false
	ts.mu.Unlock()
	if e.maxConcurrent > 0 {
		e.schedule()
	} else {
		e.startTask(ts)
	}
	return nil
}

// reserveName 为任务保留一个不与已有文件/其它任务冲突的目标文件名。
func (e *Engine) reserveName(ts *taskState) string {
	base := sanitizeName(ts.task.Name)
	if base == "" {
		base = "download.bin"
	}
	e.nameMu.Lock()
	defer e.nameMu.Unlock()
	for i := 0; i < 2000; i++ {
		candidate := base
		if i > 0 {
			ext := filepath.Ext(base)
			stem := strings.TrimSuffix(base, ext)
			candidate = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		target := filepath.Join(ts.task.Dir, candidate)
		if owner, taken := e.reserved[target]; taken && owner != ts.task.ID {
			continue
		}
		if _, err := os.Stat(target); err == nil {
			continue
		}
		e.reserved[target] = ts.task.ID
		return candidate
	}
	return base
}

// SetGlobalRate 同时更新 HTTP 系全局限速器与 BT 的全局 limiter。
func (e *Engine) SetGlobalRate(limit int64) {
	e.globalLim.SetRate(limit)
	e.mu.Lock()
	defer e.mu.Unlock()
	if limit <= 0 {
		e.btGlobal = nil
		return
	}
	burst := limit / 4
	if burst < 64<<10 {
		burst = 64 << 10
	}
	if e.btGlobal == nil {
		e.btGlobal = rate.NewLimiter(rate.Limit(limit), int(burst))
	} else {
		e.btGlobal.SetLimit(rate.Limit(limit))
		e.btGlobal.SetBurst(int(burst))
	}
}
