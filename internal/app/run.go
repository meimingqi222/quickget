package app

import (
	"runtime"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/quickget/assets"
	"github.com/meimingqi222/quickget/internal/core"
)

func Run() error {
	mygo.App.SetName("QuickGet")
	mygo.App.SetVersion(core.Version)
	mygo.App.WhenReady(func() {
		if runtime.GOOS == "darwin" {
			_ = mygo.App.Dock.SetIcon(assets.Icon512PNG)
		}
		var window *mygo.Window
		r := NewRoot(core.LoadSettings(), core.LoadTasks(), mygo.RunOnMain, func() {
			if window != nil && !window.IsDestroyed() {
				window.Invalidate()
			}
		})
		core.WritePID()
		core.InstallNativeHost()
		core.StartHTTPAPI()

		opts := mygo.WindowOptions{
			Title:   "QuickGet",
			Width:   1040,
			Height:  680,
			Content: ui.View(r.Render),
		}
		prepareStartupWindow(&opts)
		window = mygo.NewWindow(opts)
		r.window = window

		window.OnClosed(func() {
			r.Close()
			mygo.App.Quit()
		})
		mygo.App.OnWillQuit(func(*mygo.QuitEvent) {
			r.Close()
		})
		mygo.App.OnActivate(func(bool) {
			if !r.closed && r.raiseWindow != nil {
				r.raiseWindow()
			}
		})

		r.StartTick()
		r.StartClipboardWatch()
		r.StartInboxWatch()
		r.RetryPendingTransferCleanups()
		r.PumpQueue()
		r.StartUpdateScheduler()
		finishStartupWindow(window)
	})
	return mygo.App.Run()
}
