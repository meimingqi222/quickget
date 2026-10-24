package core

import "golang.org/x/sys/windows"

var (
	kernel32                       = windows.NewLazySystemDLL("kernel32.dll")
	procGetUserDefaultUILanguage   = kernel32.NewProc("GetUserDefaultUILanguage")
	procGetSystemDefaultUILanguage = kernel32.NewProc("GetSystemDefaultUILanguage")
)

const langChinese = 0x04

func DetectSystemLanguage() Language {
	langid, _, _ := procGetUserDefaultUILanguage.Call()
	if langid == 0 {
		langid, _, _ = procGetSystemDefaultUILanguage.Call()
	}
	if langid&0x3ff == langChinese {
		return LanguageZh
	}
	return LanguageEn
}

func DefaultDownloadDir() string {
	if dir, err := windows.KnownFolderPath(windows.FOLDERID_Downloads, 0); err == nil && dir != "" {
		return dir
	}
	return homeOrDot()
}
