package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Engine 是内核的入口：管理任务、事件与状态目录。
type Engine struct {
	mu        sync.Mutex
	tasks     map[string]*taskState
	stateDir  string
	emit      func(Event)
	globalLim *Limiter
}

type taskState struct {
	mu       sync.Mutex
	task     Task
	cancel   context.CancelFunc
	doneCh   chan struct{}
	limiter  *Limiter
	done     int64 // 访问需持有 mu
	paused   bool
	canceled bool
}

// New 创建引擎并加载历史任务（未完成的任务恢复为 paused，等待 Resume）。
func New(stateDir string, emit func(Event)) *Engine {
	if emit == nil {
		emit = func(Event) {}
	}
	e := &Engine{tasks: map[string]*taskState{}, stateDir: stateDir, emit: emit}
	e.globalLim = NewLimiter(0)
	_ = os.MkdirAll(e.stateDir, 0o755)
	e.loadStates()
	return e
}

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
		e.tasks[t.ID] = &taskState{task: t, doneCh: make(chan struct{}), limiter: NewLimiter(t.Options.SpeedLimit), done: done}
	}
}

func (e *Engine) saveState(ts *taskState) {
	ts.mu.Lock()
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
	opts = normalizeOptions(opts)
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
	e.startTask(ts)
	t := ts.task
	return &t, nil
}

// startTask 启动一次运行；每次运行有独立的 doneCh。
func (e *Engine) startTask(ts *taskState) {
	ts.mu.Lock()
	doneCh := make(chan struct{})
	ts.doneCh = doneCh
	ctx, cancel := context.WithCancel(context.Background())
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
	close(doneCh)
	ts.mu.Unlock()
	e.saveState(ts)
	e.emitEvent(Event{Type: "state", ID: id, Status: status, Error: errText})
}

// Pause 暂停任务（保留已下载数据）。
func (e *Engine) Pause(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	ts.paused = true
	ts.mu.Unlock()
	ts.cancel()
	return nil
}

// Cancel 取消任务。
func (e *Engine) Cancel(id string) error {
	ts := e.get(id)
	if ts == nil {
		return fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	ts.canceled = true
	ts.mu.Unlock()
	ts.cancel()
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
	ts.mu.Unlock()
	e.startTask(ts)
	return nil
}

// Wait 阻塞直到任务进入终态。
func (e *Engine) Wait(ctx context.Context, id string) (*Task, error) {
	ts := e.get(id)
	if ts == nil {
		return nil, fmt.Errorf("task %s not found", id)
	}
	ts.mu.Lock()
	doneCh := ts.doneCh
	ts.mu.Unlock()
	select {
	case <-doneCh:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	t := ts.task
	return &t, nil
}
