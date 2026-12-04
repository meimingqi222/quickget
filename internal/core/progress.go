package core

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// Control 是一次下载尝试的暂停 / 取消开关。界面只写，引擎只读。
// 每次重新开始下载都应创建新的 Control。
type Control struct {
	stop, pause atomic.Bool
	ctx         context.Context
	cancel      context.CancelFunc
}

func NewControl() *Control {
	ctx, cancel := context.WithCancel(context.Background())
	return &Control{ctx: ctx, cancel: cancel}
}

func (c *Control) Stop() {
	c.stop.Store(true)
	c.cancel()
}

func (c *Control) Pause() {
	c.pause.Store(true)
	c.cancel()
}

func (c *Control) ClearPause()       { c.pause.Store(false) }
func (c *Control) IsStop() bool      { return c.stop.Load() }
func (c *Control) IsPause() bool     { return c.pause.Load() }
func (c *Control) Interrupted() bool { return c.IsStop() || c.IsPause() }

// Context 在暂停或取消时结束，用来立刻打断进行中的网络请求。
func (c *Control) Context() context.Context { return c.ctx }

var errInterrupted = errors.New("下载已暂停或取消")

// WaitInterruptible 最多等待 d；暂停或取消时提前返回 true。
func WaitInterruptible(ctrl *Control, d time.Duration) bool {
	if ctrl.Interrupted() {
		return true
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctrl.ctx.Done():
		return true
	case <-timer.C:
		return ctrl.Interrupted()
	}
}

// LiveProgress 是跨 goroutine 进度。界面只读原子量，引擎只写。
type LiveProgress struct {
	downloaded atomic.Uint64
	total      atomic.Uint64
	// lastBytes 是上一拍的 downloaded，用来算瞬时速度。
	lastBytes atomic.Uint64
	speedBps  atomic.Uint64
}

func NewLiveProgress(downloaded, total uint64) *LiveProgress {
	p := &LiveProgress{}
	p.downloaded.Store(downloaded)
	p.total.Store(total)
	p.lastBytes.Store(downloaded)
	return p
}

func (p *LiveProgress) Add(n uint64)           { p.downloaded.Add(n) }
func (p *LiveProgress) SetDownloaded(n uint64) { p.downloaded.Store(n) }
func (p *LiveProgress) SetTotal(n uint64)      { p.total.Store(n) }
func (p *LiveProgress) Downloaded() uint64     { return p.downloaded.Load() }
func (p *LiveProgress) Total() uint64          { return p.total.Load() }
func (p *LiveProgress) Speed() uint64          { return p.speedBps.Load() }

// Reset 把已下载量和速度基线一起改成 n，续传恢复时用，避免第一拍算出虚高速度。
func (p *LiveProgress) Reset(n uint64) {
	p.downloaded.Store(n)
	p.lastBytes.Store(n)
}

// TickSpeed 按距上一拍的毫秒数更新并返回当前速度。
func (p *LiveProgress) TickSpeed(dtMs uint64) uint64 {
	now := p.downloaded.Load()
	last := p.lastBytes.Swap(now)
	var bps uint64
	if dtMs > 0 && now > last {
		bps = (now - last) * 1000 / dtMs
	}
	// 轻微平滑，避免进度条上的速度数字乱跳。
	prev := p.speedBps.Load()
	smoothed := bps
	if prev != 0 {
		smoothed = (prev*3 + bps) / 4
	}
	p.speedBps.Store(smoothed)
	return smoothed
}

// LiveMeta 是引擎往界面回传的文件名和文件清单。BT 元数据到了就会写这里。
type LiveMeta struct {
	mu   sync.Mutex
	snap LiveMetaSnapshot
}

type LiveMetaSnapshot struct {
	Filename       string
	Files          []TaskFile
	OutputDir      string
	Peers          BtPeers
	TotalFiles     int
	CompletedFiles int
	FailedFiles    int
	Scanning       bool
}

func NewLiveMeta() *LiveMeta { return &LiveMeta{} }

func (m *LiveMeta) SetFilename(name string) {
	if name == "" {
		return
	}
	m.mu.Lock()
	m.snap.Filename = name
	m.mu.Unlock()
}

func (m *LiveMeta) SetFiles(files []TaskFile) {
	m.mu.Lock()
	m.snap.Files = files
	m.mu.Unlock()
}

func (m *LiveMeta) SetOutputDir(dir string) {
	if dir == "" {
		return
	}
	m.mu.Lock()
	m.snap.OutputDir = dir
	m.mu.Unlock()
}

func (m *LiveMeta) SetPeers(peers BtPeers) {
	m.mu.Lock()
	m.snap.Peers = peers
	m.mu.Unlock()
}

func (m *LiveMeta) SetBatchStats(total, completed, failed int, scanning bool) {
	m.mu.Lock()
	m.snap.TotalFiles = total
	m.snap.CompletedFiles = completed
	m.snap.FailedFiles = failed
	m.snap.Scanning = scanning
	m.mu.Unlock()
}

func (m *LiveMeta) Snapshot() LiveMetaSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.snap
	s.Files = append([]TaskFile(nil), m.snap.Files...)
	return s
}

type OutcomeKind uint8

const (
	OutcomeCompleted OutcomeKind = iota
	OutcomePaused
	OutcomeCancelled
	OutcomeFailed
)

type JobOutcome struct {
	Kind OutcomeKind
	// Size 在完成时是成品大小，暂停时是总大小。
	Size uint64
	// Downloaded 只在暂停时有意义。
	Downloaded uint64
	// Path 是完成后的成品路径。
	Path  string
	Error string
	cause error
	// Captcha 保留网盘验证码挑战，供 CLI 等交互入口展示并重试。
	Captcha *CaptchaError
}

func Completed(size uint64, path string) JobOutcome {
	return JobOutcome{Kind: OutcomeCompleted, Size: size, Path: path}
}

func Failed(msg string) JobOutcome { return JobOutcome{Kind: OutcomeFailed, Error: msg} }

// FailedCause 保留原始错误类型；网盘验证码挑战可通过 JobOutcome.Captcha 交给交互入口。
func FailedCause(err error) JobOutcome {
	if err == nil {
		return Failed("未知错误")
	}
	var ce *CaptchaError
	if errors.As(err, &ce) {
		return JobOutcome{Kind: OutcomeFailed, Error: err.Error(), Captcha: ce, cause: err}
	}
	return JobOutcome{Kind: OutcomeFailed, Error: err.Error(), cause: err}
}

func FromInterrupt(ctrl *Control, downloaded, size uint64) JobOutcome {
	if ctrl.IsStop() {
		return JobOutcome{Kind: OutcomeCancelled}
	}
	return JobOutcome{Kind: OutcomePaused, Downloaded: downloaded, Size: size}
}
