//go:build !windows

package core

import (
	"bufio"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

func DetectSystemLanguage() Language { return LanguageFromLocaleTag(posixLocaleTag()) }

// DefaultDownloadDir 与 dirs::download_dir 一致：macOS 固定 ~/Downloads，
// Linux 读 XDG user-dirs，找不到就退回主目录。
func DefaultDownloadDir() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Downloads")
	}
	if dir := os.Getenv("XDG_DOWNLOAD_DIR"); dir != "" {
		return dir
	}
	config := os.Getenv("XDG_CONFIG_HOME")
	if config == "" {
		config = filepath.Join(home, ".config")
	}
	f, err := os.Open(filepath.Join(config, "user-dirs.dirs"))
	if err != nil {
		return home
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		v, ok := strings.CutPrefix(strings.TrimSpace(sc.Text()), "XDG_DOWNLOAD_DIR=")
		if !ok {
			continue
		}
		v = strings.Trim(v, `"`)
		v = strings.Replace(v, "$HOME", home, 1)
		if v != "" && v != home {
			return v
		}
	}
	return home
}
