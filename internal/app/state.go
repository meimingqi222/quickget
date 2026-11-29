package app

import "github.com/meimingqi222/quickget/internal/core"

type RuntimeSlot struct {
	Ctrl     *core.Control
	Progress *core.LiveProgress
	Meta     *core.LiveMeta
}

type RuntimeMap struct {
	inner map[string]*RuntimeSlot
}

func (m *RuntimeMap) ensure() {
	if m.inner == nil {
		m.inner = make(map[string]*RuntimeSlot)
	}
}

func (m *RuntimeMap) Get(id string) *RuntimeSlot {
	if m.inner == nil {
		return nil
	}
	return m.inner[id]
}

func (m *RuntimeMap) Insert(id string, slot *RuntimeSlot) {
	m.ensure()
	m.inner[id] = slot
}

func (m *RuntimeMap) Remove(id string) *RuntimeSlot {
	if m.inner == nil {
		return nil
	}
	s := m.inner[id]
	delete(m.inner, id)
	return s
}

func (m *RuntimeMap) Pause(id string) {
	if s := m.Get(id); s != nil {
		s.Ctrl.Pause()
	}
}

func (m *RuntimeMap) PauseAll() {
	for _, s := range m.inner {
		s.Ctrl.Pause()
	}
}

func (m *RuntimeMap) ResumeAll() {
	for _, s := range m.inner {
		s.Ctrl.ClearPause()
	}
}

func (m *RuntimeMap) Stop(id string) {
	if s := m.Get(id); s != nil {
		s.Ctrl.Stop()
	}
}

func (m *RuntimeMap) StopAll() {
	for _, s := range m.inner {
		s.Ctrl.Stop()
	}
}

func (m *RuntimeMap) ActiveCount() int {
	return len(m.inner)
}

func (m *RuntimeMap) TotalSpeed() uint64 {
	var total uint64
	for _, s := range m.inner {
		total += s.Progress.Speed()
	}
	return total
}

func (m *RuntimeMap) TickAll(dtMS uint64) {
	for _, s := range m.inner {
		s.Progress.TickSpeed(dtMS)
	}
}

func (m *RuntimeMap) Speeds() map[string]uint64 {
	out := make(map[string]uint64, len(m.inner))
	for id, s := range m.inner {
		out[id] = s.Progress.Speed()
	}
	return out
}

func (m *RuntimeMap) InFlightPaused() map[string]bool {
	out := make(map[string]bool, len(m.inner))
	for id, s := range m.inner {
		if s.Ctrl.IsPause() {
			out[id] = true
		}
	}
	return out
}

// SyncInto 把引擎进度、真实文件名和文件清单写回任务。有新标题或新清单时返回 true。
func (m *RuntimeMap) SyncInto(tasks []core.Task) bool {
	var dirty bool
	for i := range tasks {
		t := &tasks[i]
		s := m.Get(t.ID)
		if s == nil {
			continue
		}
		t.Downloaded = s.Progress.Downloaded()
		if total := s.Progress.Total(); total > 0 {
			t.Size = total
		}
		snap := s.Meta.Snapshot()
		if snap.Filename != "" && t.Filename != snap.Filename {
			t.Filename = snap.Filename
			dirty = true
		}
		if len(snap.Files) > 0 {
			if len(t.Files) == 0 {
				dirty = true
			}
			t.Files = snap.Files
		}
		if snap.OutputDir != "" && t.OutputDir != snap.OutputDir {
			t.OutputDir = snap.OutputDir
			dirty = true
		}
		if t.Netdisk != nil && (snap.TotalFiles > 0 || snap.Scanning != t.Netdisk.Scanning) {
			if t.Netdisk.TotalFiles != snap.TotalFiles || t.Netdisk.CompletedFiles != snap.CompletedFiles || t.Netdisk.FailedFiles != snap.FailedFiles || t.Netdisk.Scanning != snap.Scanning {
				t.Netdisk.TotalFiles = snap.TotalFiles
				t.Netdisk.CompletedFiles = snap.CompletedFiles
				t.Netdisk.FailedFiles = snap.FailedFiles
				t.Netdisk.Scanning = snap.Scanning
				dirty = true
			}
		}
		t.Peers = snap.Peers
	}
	return dirty
}
