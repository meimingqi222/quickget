package core

import (
	"math"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

// maxGrant 是单次最多授予的字节数。太小会让高限速下 grant 次数过多、等待损耗大，
// 导致实际吞吐只有目标的一半左右。取 4MiB，保证每次 grant 都能给足 100ms 的额度。
const maxGrant = 4 * 1024 * 1024

// maxSleepSlice 把限速等待切成小片，暂停 / 取消能及时生效。
const maxSleepSlice = 50 * time.Millisecond

// DownloadLimiter 是进程内共享的下载限速器。0 表示不限速。
type DownloadLimiter struct {
	limitBps atomic.Uint64
	mu       sync.Mutex
	// available 是令牌桶里剩余的额度，按实时速率补充。
	available float64
	updatedAt time.Time
}

func NewDownloadLimiter(limitBps uint64) *DownloadLimiter {
	l := &DownloadLimiter{updatedAt: time.Now()}
	l.limitBps.Store(limitBps)
	return l
}

func (l *DownloadLimiter) SetLimit(limitBps uint64) {
	l.limitBps.Store(limitBps)
	l.mu.Lock()
	l.available = 0
	l.updatedAt = time.Now()
	l.mu.Unlock()
}

func (l *DownloadLimiter) Limit() uint64 { return l.limitBps.Load() }

// Acquire 在读取网络数据前申请最多 wanted 字节的额度。暂停或取消时返回 0。
// 多 worker 并发时尽量一次给足可用的额度，减少反复等待的调度损耗。
func (l *DownloadLimiter) Acquire(wanted int, ctrl *Control) int {
	want := min(uint64(wanted), maxGrant)
	for !ctrl.Interrupted() {
		limit := l.limitBps.Load()
		if limit == 0 {
			return int(want)
		}
		l.mu.Lock()
		now := time.Now()
		l.available = math.Min(l.available+now.Sub(l.updatedAt).Seconds()*float64(limit), float64(limit))
		l.updatedAt = now
		if l.available >= float64(want) {
			l.available -= float64(want)
			l.mu.Unlock()
			return int(want)
		}
		granted := math.Floor(l.available)
		l.available -= granted
		sleep := time.Duration((float64(want) - granted) / float64(limit) * float64(time.Second))
		l.mu.Unlock()
		if granted > 0 {
			return int(granted)
		}
		// 精确等待；太短则只让出调度，避免高频唤醒抖动。
		if sleep < 200*time.Microsecond {
			runtime.Gosched()
		} else {
			WaitInterruptible(ctrl, min(sleep, maxSleepSlice))
		}
	}
	return 0
}
