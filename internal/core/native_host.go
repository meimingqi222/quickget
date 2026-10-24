package core

// Chrome Native Messaging：从 stdin 读一条 JSON，写入收件箱后退出。

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

func IsNativeHostInvocation(args []string) bool {
	for _, a := range args {
		if a == "--native-host" || strings.HasPrefix(a, "chrome-extension://") {
			return true
		}
	}
	return false
}

func RunNativeHost() {
	// 看门狗：浏览器侧协议卡住时，60 秒兜底退出避免堆积僵尸进程。
	go func() {
		time.Sleep(60 * time.Second)
		os.Exit(0)
	}()
	for {
		msg, ok := readNativeMsg(os.Stdin)
		if !ok {
			break
		}
		reply := HandleNativeMessage(msg)
		if !writeNativeMsg(os.Stdout, reply) {
			break
		}
	}
}

func HandleNativeMessage(raw []byte) map[string]any {
	var probe struct {
		Ping *bool `json:"ping"`
	}
	if json.Unmarshal(raw, &probe) == nil && probe.Ping != nil && *probe.Ping {
		EnsureGUI()
		return map[string]any{"ok": true, "gui": GUIAlive()}
	}
	var job CaptureJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	if strings.TrimSpace(job.URL) == "" {
		return map[string]any{"ok": false, "error": "empty url"}
	}
	if _, err := EnqueueCapture(job); err != nil {
		return map[string]any{"ok": false, "error": err.Error()}
	}
	EnsureGUI()
	return map[string]any{"ok": true, "gui": GUIAlive()}
}

func readNativeMsg(r io.Reader) ([]byte, bool) {
	var lenBuf [4]byte
	if _, err := io.ReadFull(r, lenBuf[:]); err != nil {
		return nil, false
	}
	n := binary.LittleEndian.Uint32(lenBuf[:])
	if n == 0 || n > 4*1024*1024 {
		return nil, false
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return nil, false
	}
	if !json.Valid(buf) {
		return nil, false
	}
	return buf, true
}

func writeNativeMsg(w io.Writer, v any) bool {
	bytes, err := json.Marshal(v)
	if err != nil {
		return false
	}
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(bytes)))
	if _, err := w.Write(lenBuf[:]); err != nil {
		return false
	}
	if _, err := w.Write(bytes); err != nil {
		return false
	}
	return true
}
