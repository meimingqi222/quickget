package app

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/meimingqi222/quickget/internal/core"
	"github.com/meimingqi222/quickget/internal/platform"
	view "github.com/meimingqi222/quickget/internal/ui"
)

func (r *Root) StartUpdateScheduler() {
	if platform.IsPackagedInstall() {
		platform.CleanupPreviousUpdateLeftovers()
	}
	if r.updateTaskRunning || !platform.IsPackagedInstall() || !r.settings.AutoCheckUpdates {
		return
	}
	r.updateTaskRunning = true
	go func() {
		timer := time.NewTimer(time.Duration(core.FirstCheckDelayMS) * time.Millisecond)
		defer timer.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-timer.C:
				var keep bool
				done := make(chan struct{})
				r.publish(func() {
					r.checkForUpdatesInternal(false)
					keep = r.settings.AutoCheckUpdates
					if !keep {
						r.updateTaskRunning = false
					}
					close(done)
				})
				select {
				case <-done:
				case <-r.ctx.Done():
					return
				}
				if !keep {
					return
				}
				timer.Reset(time.Duration(core.CheckIntervalMS) * time.Millisecond)
			}
		}
	}()
}

func (r *Root) CheckForUpdatesManual() {
	if !platform.IsPackagedInstall() {
		r.status = core.NewText("开发环境中已跳过版本更新检测", "Update check skipped in dev environment")
		r.changed()
		return
	}
	r.checkForUpdatesInternal(true)
}

func (r *Root) checkForUpdatesInternal(manual bool) {
	if !platform.IsPackagedInstall() || (!manual && !r.settings.AutoCheckUpdates) || r.updateChecking {
		return
	}
	switch r.updateStatus.Kind {
	case core.UpdateDownloading, core.UpdateVerifying, core.UpdateDownloaded, core.UpdateInstalling:
		if manual {
			r.OpenUpdateDialog()
		}
		return
	}
	current := core.Version
	var skipped *string
	if r.settings.SkippedUpdate != nil {
		v := *r.settings.SkippedUpdate
		skipped = &v
	}
	r.updateChecking = true
	r.updateStatus = core.UpdateStatus{Kind: core.UpdateChecking, CurrentVersion: current}
	r.changed()

	go func() {
		release, err := core.FetchLatestRelease(15 * time.Second)
		var status core.UpdateStatus
		if err == nil {
			status, err = core.EvaluateRelease(current, &release, core.CandidateAssetNames(core.CurrentTarget()))
		}
		r.publish(func() {
			r.updateChecking = false
			now := time.Now().Unix()
			r.settings.LastUpdateCheckAt = &now
			if r.saveSettings != nil {
				r.saveSettings(r.settings)
			}
			if err != nil {
				msg := err.Error()
				core.Logf("更新检查失败: %s", msg)
				r.updateStatus = core.UpdateStatus{
					Kind:           core.UpdateError,
					CurrentVersion: current,
					Operation:      core.UpdateCheck,
					Message:        msg,
				}
				if manual {
					r.status = core.Bilingual(func(l core.Language) string {
						return fmt.Sprintf("%s: %s", view.TrUpdateFailed(l), msg)
					})
					r.OpenUpdateDialog()
				}
				return
			}
			switch status.Kind {
			case core.UpdateAvailable:
				if !manual && core.IsSkipped(status.LatestVersion, skipped) {
					r.updateStatus = core.UpdateStatus{Kind: core.UpdateNotAvailable, CurrentVersion: current}
				} else {
					r.updateStatus = status
					if manual {
						r.OpenUpdateDialog()
					}
				}
			case core.UpdateNotAvailable:
				r.updateStatus = status
				if manual {
					r.status = core.Bilingual(view.TrUpdateLatest)
				}
			default:
				r.updateStatus = status
			}
		})
	}()
}

func (r *Root) OpenUpdateDialog() {
	if !r.updateStatus.WantsAttention() {
		return
	}
	r.showUpdateDialog = true
	r.changed()
}

func (r *Root) DismissUpdateDialog() {
	r.showUpdateDialog = false
	r.changed()
}

func (r *Root) SkipThisUpdateVersion() {
	if v := r.updateStatus.LatestVersionValue(); v != nil {
		val := *v
		r.settings.SkippedUpdate = &val
		if r.saveSettings != nil {
			r.saveSettings(r.settings)
		}
	}
	r.showUpdateDialog = false
	if r.updateStatus.Kind == core.UpdateAvailable {
		r.updateStatus = core.UpdateStatus{Kind: core.UpdateNotAvailable, CurrentVersion: core.Version}
	}
	r.changed()
}

func (r *Root) StartUpdateDownload() {
	if r.updateStatus.Kind != core.UpdateAvailable {
		return
	}
	cache, ok := platform.UpdateCacheDir()
	if !ok {
		r.updateStatus = core.UpdateStatus{
			Kind:           core.UpdateError,
			CurrentVersion: r.updateStatus.CurrentVersion,
			Operation:      core.UpdateDownload,
			Message:        "无法获取更新缓存目录",
		}
		r.changed()
		return
	}
	st := r.updateStatus
	st.Kind = core.UpdateDownloading
	st.Progress = core.DownloadProgress{}
	r.updateStatus = st
	r.updateLiveMu.Lock()
	r.updateLiveProgress = &core.DownloadProgress{}
	r.updateLiveMu.Unlock()
	r.changed()

	go func() {
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-r.ctx.Done():
				return
			case <-ticker.C:
				var downloading bool
				done := make(chan struct{})
				r.publish(func() {
					downloading = r.updateStatus.Kind == core.UpdateDownloading
					close(done)
				})
				select {
				case <-done:
				case <-r.ctx.Done():
					return
				}
				if !downloading {
					return
				}
			}
		}
	}()

	go func() {
		zipPath := filepath.Join(cache, st.AssetName)
		sidecarPath := filepath.Join(cache, st.AssetName+".sha256")
		err := core.DownloadUpdateToFile(st.AssetURL, zipPath, func(transferred uint64, total *uint64) {
			var pct float32
			if total != nil && *total > 0 {
				pct = min(max(float32(transferred)/float32(*total)*100, 0), 100)
			}
			r.updateLiveMu.Lock()
			if r.updateLiveProgress != nil {
				r.updateLiveProgress.Transferred = transferred
				r.updateLiveProgress.Total = total
				r.updateLiveProgress.Percent = pct
			}
			r.updateLiveMu.Unlock()
		})
		var payload string
		if err == nil {
			var sidecar string
			sidecar, err = core.FetchUpdateText(st.ChecksumURL, 20*time.Second)
			if err == nil {
				_ = os.WriteFile(sidecarPath, []byte(sidecar), 0o600)
				err = core.VerifyChecksum(zipPath, sidecar)
			}
			if err == nil {
				payload, err = core.ExtractUpdateZip(zipPath, cache)
			}
		}
		r.publish(func() {
			r.updateLiveMu.Lock()
			r.updateLiveProgress = nil
			r.updateLiveMu.Unlock()
			if err != nil {
				msg := err.Error()
				core.Logf("更新下载/校验失败: %s", msg)
				r.updateStatus = core.UpdateStatus{
					Kind:           core.UpdateError,
					CurrentVersion: core.Version,
					Operation:      core.UpdateDownload,
					Message:        msg,
				}
				return
			}
			r.updateStatus = core.UpdateStatus{
				Kind:           core.UpdateDownloaded,
				CurrentVersion: core.Version,
				LatestVersion:  st.LatestVersion,
				Payload:        payload,
			}
		})
	}()
}

func (r *Root) ApplyUpdateNow() {
	if r.updateStatus.Kind != core.UpdateDownloaded {
		return
	}
	st := r.updateStatus
	r.updateStatus = core.UpdateStatus{
		Kind:           core.UpdateInstalling,
		CurrentVersion: st.CurrentVersion,
		LatestVersion:  st.LatestVersion,
	}
	r.changed()

	r.runtime.StopAll()
	for i := range r.tasks {
		if r.tasks[i].Status.IsActive() {
			r.tasks[i].Status = core.StatusPaused
		}
	}
	r.Persist()

	if err := platform.ApplyUpdateAndRestart(st.Payload); err != nil {
		msg := err.Error()
		core.Logf("更新替换失败: %s", msg)
		r.updateStatus = core.UpdateStatus{
			Kind:           core.UpdateError,
			CurrentVersion: core.Version,
			Operation:      core.UpdateInstall,
			Message:        msg,
		}
		r.changed()
		return
	}
	if r.quitApp != nil {
		r.quitApp()
	}
}
