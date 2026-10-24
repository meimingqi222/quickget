//go:build windows

package platform

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	shell32DLL        = windows.NewLazySystemDLL("shell32.dll")
	procSHFileOpW     = shell32DLL.NewProc("SHFileOperationW")
	procShellExecuteW = shell32DLL.NewProc("ShellExecuteW")
	kernel32DLL       = windows.NewLazySystemDLL("kernel32.dll")
	procAttachConsole = kernel32DLL.NewProc("AttachConsole")
)

type shFileOpStructW struct {
	hwnd                  uintptr
	wFunc                 uint32
	pFrom                 *uint16
	pTo                   *uint16
	fFlags                uint16
	fAnyOperationsAborted int32
	hNameMappings         uintptr
	lpszProgressTitle     *uint16
}

func RevealInExplorer(path string) {
	if _, err := os.Stat(path); err != nil {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			OpenFolder(dir)
		}
		return
	}
	_ = exec.Command("explorer", "/select,", path).Start()
}

func OpenInDefaultApp(path string) {
	if _, err := os.Stat(path); err != nil {
		return
	}
	_ = exec.Command("cmd", "/C", "start", "", path).Start()
}

func OpenFolder(path string) {
	_ = exec.Command("explorer", path).Start()
}

func OpenURL(url string) error {
	if !strings.HasPrefix(url, "https://") && !strings.HasPrefix(url, "http://") {
		return errors.New("不支持的 URL 协议")
	}
	p, err := syscall.UTF16PtrFromString(url)
	if err != nil {
		return err
	}
	verb, _ := syscall.UTF16PtrFromString("open")
	r, _, _ := procShellExecuteW.Call(0, uintptr(unsafe.Pointer(verb)), uintptr(unsafe.Pointer(p)), 0, 0, 1)
	if r <= 32 {
		return fmt.Errorf("ShellExecuteW 返回 %d", r)
	}
	return nil
}

func MoveToTrash(path string) error {
	p, err := trashPath(path)
	if err != nil {
		return err
	}
	from, err := syscall.UTF16FromString(p)
	if err != nil {
		return err
	}
	from = append(from, 0)
	// FO_DELETE = 3, FOF_ALLOWUNDO(0x40) | FOF_NOCONFIRMATION(0x10) | FOF_NOERRORUI(0x400) | FOF_SILENT(0x04)
	op := shFileOpStructW{
		wFunc:  3,
		pFrom:  &from[0],
		fFlags: 0x0040 | 0x0010 | 0x0400 | 0x0004,
	}
	rc, _, _ := procSHFileOpW.Call(uintptr(unsafe.Pointer(&op)))
	runtime.KeepAlive(from)
	if rc != 0 {
		return fmt.Errorf("SHFileOperationW 返回 0x%08X", rc)
	}
	if op.fAnyOperationsAborted != 0 {
		return errors.New("回收站操作被中止")
	}
	return nil
}

func AttachParentConsole() {
	const attachParentProcess = ^uintptr(0)
	_, _, _ = procAttachConsole.Call(attachParentProcess)
}

func RegisterNativeHost(jsonPath string) {
	keys := []string{
		`Software\Google\Chrome\NativeMessagingHosts\com.quickget.host`,
		`Software\Chromium\NativeMessagingHosts\com.quickget.host`,
		`Software\Microsoft\Edge\NativeMessagingHosts\com.quickget.host`,
		`Software\BraveSoftware\Brave-Browser\NativeMessagingHosts\com.quickget.host`,
	}
	for _, key := range keys {
		k, _, err := registry.CreateKey(registry.CURRENT_USER, key, registry.SET_VALUE)
		if err != nil {
			continue
		}
		_ = k.SetStringValue("", jsonPath)
		_ = k.Close()
	}
}

func LockExclusive(file *os.File, blocking bool) bool {
	var flags uint32 = windows.LOCKFILE_EXCLUSIVE_LOCK
	if !blocking {
		flags |= windows.LOCKFILE_FAIL_IMMEDIATELY
	}
	var ov windows.Overlapped
	return windows.LockFileEx(windows.Handle(file.Fd()), flags, 0, 1, 0, &ov) == nil
}

func AliveWithImage(pid uint32, expected string) bool {
	const stillActive = 259
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil || h == 0 {
		return false
	}
	defer windows.CloseHandle(h)

	var exitCode uint32
	if err := windows.GetExitCodeProcess(h, &exitCode); err == nil && exitCode != stillActive {
		return false
	}
	var buf [1024]uint16
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil || size == 0 {
		return false
	}
	imgPath := syscall.UTF16ToString(buf[:size])
	return strings.EqualFold(filepath.Base(imgPath), expected)
}

func IsPackagedInstall() bool {
	exe, err := os.Executable()
	return err == nil && !LooksLikeDevBuild(exe)
}

func CleanupPreviousUpdateLeftovers() {
	if exe, err := os.Executable(); err == nil {
		RemoveUpdateBackup(exe, false)
	}
}

func ApplyUpdateAndRestart(payload string) error {
	info, err := os.Stat(payload)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("更新包缺失载荷: %s", payload)
	}
	current, err := os.Executable()
	if err != nil {
		return fmt.Errorf("获取当前可执行文件路径失败: %v", err)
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
	script := filepath.Join(cache, "apply-update.ps1")
	body := WindowsReplaceScript(current, payload, filepath.Join(cache, "apply-update.log"), os.Getpid())
	if err := os.WriteFile(script, []byte(body), 0o600); err != nil {
		return fmt.Errorf("写入更新脚本失败: %v", err)
	}
	const base = 0x08000000 | 0x00000200 // CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP
	for _, flags := range []uint32{base | 0x01000000, base} {
		cmd := exec.Command("powershell", "-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script)
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: flags, HideWindow: true}
		err = cmd.Start()
		if err == nil {
			return cmd.Process.Release()
		}
	}
	return fmt.Errorf("启动更新辅助进程失败: %v", err)
}
