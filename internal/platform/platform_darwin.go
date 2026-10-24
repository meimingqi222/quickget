//go:build darwin

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"github.com/ebitengine/purego"
	"github.com/ebitengine/purego/objc"
)

var (
	trashFoundation struct {
		sync.Once
		err error
	}
	libSystemOnce sync.Once
	fnProcPidpath func(pid int32, buf uintptr, bufsize uint32) int32
)

func RevealInExplorer(path string) {
	if _, err := os.Stat(path); err != nil {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			OpenFolder(dir)
		}
		return
	}
	_ = exec.Command("open", "-R", path).Start()
}

func OpenInDefaultApp(path string) {
	if _, err := os.Stat(path); err != nil {
		return
	}
	_ = exec.Command("open", path).Start()
}

func OpenFolder(path string) {
	_ = exec.Command("open", path).Start()
}

func OpenURL(url string) error {
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return errors.New("不支持的 URL 协议")
	}
	cmd := exec.Command("/usr/bin/open", url)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}

func MoveToTrash(path string) error {
	err := moveToTrashWithFileManager(path)
	if err == nil {
		return nil
	}
	p, pathErr := trashPath(path)
	if pathErr != nil {
		return pathErr
	}
	cmd := exec.Command("/usr/bin/osascript", "-", p)
	cmd.Stdin = strings.NewReader("on run argv\nset targetPath to POSIX file (item 1 of argv)\ntell application \"Finder\" to delete targetPath\nend run")
	out, finderErr := cmd.CombinedOutput()
	if finderErr == nil {
		return nil
	}
	msg := strings.TrimSpace(string(out))
	if msg == "" {
		msg = finderErr.Error()
	}
	return fmt.Errorf("%v；Finder 回退也失败：%s", err, msg)
}

func moveToTrashWithFileManager(path string) error {
	p, err := trashPath(path)
	if err != nil {
		return err
	}
	trashFoundation.Do(func() {
		_, trashFoundation.err = purego.Dlopen("/System/Library/Frameworks/Foundation.framework/Foundation", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	})
	if trashFoundation.err != nil {
		return trashFoundation.err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pool := objc.ID(objc.GetClass("NSAutoreleasePool")).Send(objc.RegisterName("new"))
	defer pool.Send(objc.RegisterName("drain"))
	s := objc.ID(objc.GetClass("NSString")).Send(objc.RegisterName("alloc"))
	s = s.Send(objc.RegisterName("initWithUTF8String:"), p)
	if s == 0 {
		return errors.New("NSString 创建失败")
	}
	defer s.Send(objc.RegisterName("release"))
	u := objc.ID(objc.GetClass("NSURL")).Send(objc.RegisterName("fileURLWithPath:"), s)
	fm := objc.ID(objc.GetClass("NSFileManager")).Send(objc.RegisterName("defaultManager"))
	var nativeError objc.ID
	if u == 0 || fm == 0 {
		return errors.New("NSFileManager 不可用")
	}
	if !objc.Send[bool](fm, objc.RegisterName("trashItemAtURL:resultingItemURL:error:"), u, uintptr(0), &nativeError) {
		return errors.New("移入废纸篓失败")
	}
	return nil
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
	if syscall.Kill(int(pid), 0) != nil {
		return false
	}
	libSystemOnce.Do(func() {
		if h, err := purego.Dlopen("/usr/lib/libSystem.B.dylib", purego.RTLD_LAZY); err == nil {
			purego.RegisterLibFunc(&fnProcPidpath, h, "proc_pidpath")
		}
	})
	if fnProcPidpath == nil {
		return true
	}
	var buf [1024]byte
	n := fnProcPidpath(int32(pid), uintptr(unsafe.Pointer(&buf[0])), uint32(len(buf)))
	if n <= 0 {
		return true
	}
	return filepath.Base(string(buf[:n])) == expected
}

func IsPackagedInstall() bool {
	exe, err := os.Executable()
	_, bundle := UpdateBundleForExecutable(exe)
	return err == nil && bundle && !LooksLikeDevBuild(exe)
}

func CleanupPreviousUpdateLeftovers() {
	if exe, err := os.Executable(); err == nil {
		if bundle, ok := UpdateBundleForExecutable(exe); ok {
			RemoveUpdateBackup(bundle, true)
		}
	}
}

func ApplyUpdateAndRestart(payload string) error {
	info, err := os.Stat(payload)
	if err != nil || !info.IsDir() {
		return fmt.Errorf("更新包缺失载荷: %s", payload)
	}
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("获取当前可执行文件路径失败: %v", err)
	}
	current, ok := UpdateBundleForExecutable(exe)
	if !ok {
		return errors.New("当前程序不在 .app 包内运行，无法自动替换")
	}
	if current == payload {
		return errors.New("载荷与当前正在运行的程序相同")
	}
	if err := updateWriteProbe(current); err != nil {
		return err
	}
	cache, err := prepareUpdateCache()
	if err != nil {
		return err
	}
	script := filepath.Join(cache, "apply-update.sh")
	body := MacosBundleReplaceScript(current, payload, filepath.Join(cache, "apply-update.log"), os.Getpid())
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		return fmt.Errorf("写入更新脚本失败: %v", err)
	}
	cmd := exec.Command("/bin/bash", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("启动更新辅助进程失败: %v", err)
	}
	return cmd.Process.Release()
}
