package core

import (
	"runtime"
	"sync"
)

// WorkerBudget 是进程级网络 worker 预算，防止多个任务各自开满连接而争抢资源。
type WorkerBudget struct {
	slots chan struct{}
}

func NewWorkerBudget(limit int) *WorkerBudget {
	return &WorkerBudget{slots: make(chan struct{}, max(limit, 1))}
}

// Acquire 等到有空位为止；暂停或取消时返回 nil。
func (b *WorkerBudget) Acquire(ctrl *Control) *WorkerPermit {
	if ctrl.Interrupted() {
		return nil
	}
	select {
	case b.slots <- struct{}{}:
		return &WorkerPermit{budget: b}
	case <-ctrl.Context().Done():
		return nil
	}
}

type WorkerPermit struct {
	budget *WorkerBudget
	once   sync.Once
}

// Release 归还名额。重复调用无副作用，便于 defer 与提前释放并用。
func (p *WorkerPermit) Release() {
	if p == nil {
		return
	}
	p.once.Do(func() { <-p.budget.slots })
}

var networkBudget = sync.OnceValue(func() *WorkerBudget {
	return NewWorkerBudget(min(max(runtime.NumCPU()*4, 8), 32))
})

// AcquireNetworkWorker 取得所有 HTTP/HLS/FTP 传输共享的进程级预算。默认按 CPU 调整，
// 避免桌面端多任务同时启动时把数百个阻塞连接堆到系统上。
func AcquireNetworkWorker(ctrl *Control) *WorkerPermit {
	return networkBudget().Acquire(ctrl)
}
