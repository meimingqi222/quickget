package ui

import (
	"testing"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/quickget/internal/core"
)

func TestShellAndDialogsRenderHeadless(t *testing.T) {
	now := int64(1700000000)
	tasks := []core.Task{
		{
			ID:          "1",
			URL:         "https://example.com/ubuntu.iso",
			Filename:    "ubuntu-24.04-desktop-amd64.iso",
			SaveDir:     "/tmp/downloads",
			Protocol:    core.ProtocolHTTP,
			Status:      core.StatusDownloading,
			Size:        100_000_000,
			Downloaded:  42_000_000,
			Connections: 16,
			CreatedAt:   now,
			StartedAt:   &now,
		},
		{
			ID:         "2",
			URL:        "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
			Filename:   "Album",
			SaveDir:    "/tmp/downloads",
			OutputDir:  "/tmp/downloads/Album",
			Protocol:   core.ProtocolMagnet,
			Status:     core.StatusCompleted,
			Size:       370_000,
			Downloaded: 370_000,
			CreatedAt:  now,
			StartedAt:  &now,
			FinishedAt: &now,
			Files: []core.TaskFile{
				{Path: "a.bin", Size: 300_000, Downloaded: 300_000},
				{Path: "disc2/b.bin", Size: 70_000, Downloaded: 70_000},
			},
		},
		{
			ID:       "3",
			URL:      "ftp://example.com/bad.bin",
			Filename: "bad.bin",
			SaveDir:  "/tmp/downloads",
			Protocol: core.ProtocolFTP,
			Status:   core.StatusFailed,
			Error:    "connection refused",
		},
	}

	for _, lang := range []Language{LanguageZh, LanguageEn} {
		for _, view := range AllViews {
			sh := Shell{
				Language:        lang,
				View:            view,
				Version:         "0.1.3",
				UpdateAttention: true,
				URLInput:        "https://example.com/file.zip",
				ClipHint:        "https://example.com/clip.zip",
				Tasks:           tasks,
				Speeds:          map[string]uint64{"1": 4_200_000},
				Selected:        map[string]bool{"1": true},
				InspectorTaskID: "2",
				Settings:        core.DefaultSettings(),
			}
			img := ui.Render(func(c *ui.Context) {
				sh.Render(c, ShellActions{})
				cd := ConfirmDialog{
					Open:     true,
					Language: lang,
					Kind:     ConfirmAddURLs,
					Count:    3,
					Names:    []string{"a.zip", "b.zip"},
					Extra:    1,
				}
				cd.Render(c, ConfirmDialogActions{})
				ud := UpdateDialog{
					Open:     true,
					Language: lang,
					Status: core.UpdateStatus{
						Kind:          core.UpdateAvailable,
						LatestVersion: "0.2.0",
						Notes:         "Faster Go build",
						ReleaseURL:    "https://github.com/meimingqi222/quickget/releases/tag/v0.2.0",
					},
					ActiveTaskCount: 1,
				}
				ud.Render(c, UpdateDialogActions{})
			}, 1040, 680, 1.0)
			if img == nil || img.Bounds().Dx() != 1040 || img.Bounds().Dy() != 680 {
				t.Fatalf("unexpected image bounds for lang=%v view=%v", lang, view)
			}
		}
	}
}
