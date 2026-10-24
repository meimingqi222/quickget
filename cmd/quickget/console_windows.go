//go:build windows

package main

import (
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unsafe"

	"github.com/meimingqi222/quickget/internal/core"
)

func init() {
	if windowsTestBinary() {
		return
	}
	if windowsConsoleArgs(os.Args[1:]) {
		attachParentConsole()
		return
	}
	if os.Getenv("QG_WINDOWS_GUI") == "1" || windowsSubsystem() == 2 {
		hideOwnedConsole()
		return
	}
	hideOwnedConsole()
	if relaunchWithoutConsole() {
		os.Exit(0)
	}
}

func windowsTestBinary() bool {
	if strings.Contains(strings.ToLower(filepath.Base(os.Args[0])), ".test") {
		return true
	}
	for _, arg := range os.Args {
		if strings.HasPrefix(arg, "-test.") {
			return true
		}
	}
	return false
}

func windowsConsoleArgs(args []string) bool {
	if core.IsNativeHostInvocation(args) {
		return true
	}
	if len(args) > 0 && !slices.Contains(args, "--gui") {
		return true
	}
	return false
}

func relaunchWithoutConsole() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	cmd := exec.Command(exe, os.Args[1:]...)
	cmd.Env = append(os.Environ(), "QG_WINDOWS_GUI=1")
	if dir, err := os.Getwd(); err == nil {
		cmd.Dir = dir
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: 0x08000008}
	return cmd.Start() == nil
}

func windowsSubsystem() int {
	exe, err := os.Executable()
	if err != nil {
		return 0
	}
	f, err := os.Open(exe)
	if err != nil {
		return 0
	}
	defer f.Close()
	var hdr [64]byte
	if _, err = f.Read(hdr[:]); err != nil || hdr[0] != 'M' || hdr[1] != 'Z' {
		return 0
	}
	pe := int64(binary.LittleEndian.Uint32(hdr[0x3C:]))
	var opt [96]byte
	if _, err = f.ReadAt(opt[:], pe); err != nil || binary.LittleEndian.Uint32(opt[:4]) != 0x00004550 {
		return 0
	}
	magic := binary.LittleEndian.Uint16(opt[24:])
	switch magic {
	case 0x10B:
		return int(binary.LittleEndian.Uint16(opt[24+64:]))
	case 0x20B:
		return int(binary.LittleEndian.Uint16(opt[24+68:]))
	default:
		return 0
	}
}

func hideOwnedConsole() {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	user32 := syscall.NewLazyDLL("user32.dll")
	hwnd, _, _ := kernel32.NewProc("GetConsoleWindow").Call()
	if hwnd == 0 || !consoleOwned() {
		return
	}
	_, _, _ = user32.NewProc("ShowWindow").Call(hwnd, 0)
	_, _, _ = kernel32.NewProc("FreeConsole").Call()
}

func consoleOwned() bool {
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	var ids [64]uint32
	n, _, _ := kernel32.NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&ids[0])), uintptr(len(ids)))
	return n == 1
}

func attachParentConsole() {
	if stdHandleWorks(syscall.STD_OUTPUT_HANDLE) {
		return
	}
	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	r, _, _ := kernel32.NewProc("AttachConsole").Call(^uintptr(0))
	if r == 0 {
		return
	}
	reopenConsole(syscall.STD_OUTPUT_HANDLE, &os.Stdout, "stdout")
	reopenConsole(syscall.STD_ERROR_HANDLE, &os.Stderr, "stderr")
}

func stdHandleWorks(which int) bool {
	h, err := syscall.GetStdHandle(which)
	if err != nil || h == 0 || h == syscall.InvalidHandle {
		return false
	}
	ft, err := syscall.GetFileType(syscall.Handle(h))
	return err == nil && ft != syscall.FILE_TYPE_UNKNOWN
}

func reopenConsole(which int, file **os.File, name string) {
	h, err := syscall.GetStdHandle(which)
	if err != nil || h == 0 || h == syscall.InvalidHandle {
		return
	}
	*file = os.NewFile(uintptr(h), name)
}
