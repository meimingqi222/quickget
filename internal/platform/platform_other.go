//go:build !windows && !darwin

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

func RevealInExplorer(path string) {
	if dir := filepath.Dir(path); dir != "" {
		_ = exec.Command("xdg-open", dir).Start()
	}
}

func OpenInDefaultApp(path string) {
	_ = exec.Command("xdg-open", path).Start()
}

func OpenFolder(path string) {
	_ = exec.Command("xdg-open", path).Start()
}

func OpenURL(url string) error {
	cmd := exec.Command("xdg-open", url)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func MoveToTrash(path string) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return nil
	}
	if err := exec.Command("gio", "trash", "--", path).Run(); err == nil {
		return nil
	}
	return errors.New("当前平台没有回收站")
}

func AttachParentConsole()      {}
func RegisterNativeHost(string) {}

func LockExclusive(file *os.File, blocking bool) bool {
	how := syscall.LOCK_EX
	if !blocking {
		how |= syscall.LOCK_NB
	}
	return syscall.Flock(int(file.Fd()), how) == nil
}

func AliveWithImage(pid uint32, expected string) bool {
	if err := syscall.Kill(int(pid), 0); err != nil {
		return !errors.Is(err, syscall.ESRCH)
	}
	target, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
	if err != nil {
		return true
	}
	return filepath.Base(target) == expected
}

func IsPackagedInstall() bool            { return false }
func CleanupPreviousUpdateLeftovers()    {}
func ApplyUpdateAndRestart(string) error { return errors.New("当前平台不支持自动更新") }
