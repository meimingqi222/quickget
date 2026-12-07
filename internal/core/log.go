package core

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 文件日志。尽力而为，写不进去就静默放弃。

const maxLogBytes = 2 * 1024 * 1024

var (
	logMu   sync.Mutex
	logFile = sync.OnceValue(openLog)
)

func LogPath() (string, bool) {
	dir, ok := AppDir()
	return filepath.Join(dir, "quickget.log"), ok
}

func openLog() *os.File {
	path, ok := LogPath()
	if !ok || os.MkdirAll(filepath.Dir(path), 0o755) != nil {
		return nil
	}
	if st, err := os.Stat(path); err == nil && st.Size() > maxLogBytes {
		old := filepath.Join(filepath.Dir(path), "quickget.log.1")
		_ = os.Remove(old)
		_ = os.Rename(path, old)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil
	}
	return f
}

func InitLog() {
	logf("===== QuickGet v%s 启动 | pid=%d =====", Version, os.Getpid())
}

// Logf 写一行带时间戳的日志。
func Logf(format string, args ...any) { logf(format, args...) }

func logf(format string, args ...any) {
	f := logFile()
	if f == nil {
		return
	}
	line := fmt.Sprintf("[%s] %s\n", time.Now().Format("2006-01-02 15:04:05"), ScrubURLs(fmt.Sprintf(format, args...)))
	logMu.Lock()
	_, _ = f.WriteString(line)
	logMu.Unlock()
}
