package ui

import (
	"strings"
	"testing"

	"github.com/meimingqi222/quickget/internal/core"
)

func TestPeerLineIdleConnectingAndSplit(t *testing.T) {
	if got := TrDetailPeers(LanguageZh, core.BtPeers{}); got != "还没有节点" {
		t.Fatalf("got %q", got)
	}
	if got := TrDetailPeers(LanguageZh, core.BtPeers{Connecting: 3, Seen: 15}); got != "正在连接 3 · 已知 15" {
		t.Fatalf("got %q", got)
	}
	if got := TrDetailPeers(LanguageZh, core.BtPeers{Live: 12, LiveTCP: 10, LiveUTP: 2, Seen: 80}); got != "连接 12（TCP 10 / uTP 2）· 已知 80" {
		t.Fatalf("got %q", got)
	}
	if got := TrDetailPeers(LanguageEn, core.BtPeers{Live: 8, LiveTCP: 8, Seen: 20}); got != "8 live · 20 seen" {
		t.Fatalf("got %q", got)
	}
}

func TestConfirmCopyMentionsTrashAndKeepsFiles(t *testing.T) {
	if !strings.Contains(TrConfirmDeleteBody(LanguageZh, "a.zip"), "废纸篓") {
		t.Fatal("missing 废纸篓")
	}
	if !strings.Contains(TrConfirmDeleteBody(LanguageEn, "a.zip"), "Trash") {
		t.Fatal("missing Trash")
	}
	if !strings.Contains(TrConfirmClearBody(LanguageZh, 3), "3") {
		t.Fatal("missing count")
	}
	if !strings.Contains(TrConfirmClearBody(LanguageEn, 3), "download folder") {
		t.Fatal("missing download folder")
	}
}

func TestBulkAddConfirmMentionsCount(t *testing.T) {
	if !strings.Contains(TrConfirmAddTitle(LanguageZh, 12), "12") {
		t.Fatal("missing 12 in title")
	}
	if !strings.Contains(TrConfirmAddBody(LanguageZh, 12), "12") || !strings.Contains(TrConfirmAddBody(LanguageEn, 12), "12") {
		t.Fatal("missing 12 in body")
	}
	if got := TrConfirmAddMore(LanguageZh, 4); got != "还有 4 个" {
		t.Fatalf("got %q", got)
	}
	if got := TrClipboardHintN(LanguageZh, 5); got != "剪贴板中有 5 条链接，是否下载？" {
		t.Fatalf("got %q", got)
	}
	if TrBtnPauseAll(LanguageZh) != "全部暂停" || TrBtnResumeAll(LanguageEn) != "Resume all" {
		t.Fatal("button copy mismatch")
	}
	if TrStatusHeldCaptures(LanguageZh, 3) != "已加入 3 项，先暂停" || TrStatusHeldCaptures(LanguageEn, 3) != "Added 3 items, paused" {
		t.Fatal("held captures copy mismatch")
	}
}
