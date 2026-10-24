//go:build windows

package app

import (
	"sync"
	"syscall"
	"time"
	"unsafe"

	"github.com/egoist/mygo"
	view "github.com/meimingqi222/quickget/internal/ui"
)

const dwmwaCloak = 13

func prepareStartupWindow(opts *mygo.WindowOptions) {
	opts.Hidden = true
	opts.BackgroundColor = view.ShellBackground
}

func finishStartupWindow(w *mygo.Window) {
	var once sync.Once
	shown := false
	show := func() {
		if shown || w.IsDestroyed() {
			return
		}
		shown = true
		w.Show()
	}
	reveal := func() {
		once.Do(func() {
			if w.IsDestroyed() {
				return
			}
			_, _, _ = syscall.NewLazyDLL("dwmapi.dll").NewProc("DwmFlush").Call()
			setWindowCloak(w.NativeHandle(), false)
			show()
		})
	}
	w.OnReadyToShow(reveal)
	setWindowCloak(w.NativeHandle(), true)
	show()
	time.AfterFunc(2*time.Second, func() { mygo.RunOnMain(reveal) })
}

func setWindowCloak(hwnd uintptr, on bool) {
	if hwnd == 0 {
		return
	}
	var v int32
	if on {
		v = 1
	}
	_, _, _ = syscall.NewLazyDLL("dwmapi.dll").NewProc("DwmSetWindowAttribute").Call(
		hwnd, dwmwaCloak, uintptr(unsafe.Pointer(&v)), unsafe.Sizeof(v))
}
