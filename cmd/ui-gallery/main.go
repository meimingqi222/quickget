// ui-gallery is a non-destructive migration fixture for QuickGet.
package main

import (
	"flag"
	"fmt"
	"image/png"
	"log"
	"os"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/quickget/internal/core"
	appui "github.com/meimingqi222/quickget/internal/ui"
)

func main() {
	english := flag.Bool("en", false, "English fixture")
	page := flag.String("page", "all", "all, active, done, failed or settings")
	state := flag.String("state", "found", "empty or found")
	inspector := flag.Bool("inspector", false, "open task inspector panel")
	selected := flag.Bool("selected", false, "show batch selection toolbar")
	clip := flag.Bool("clip", false, "show clipboard hint banner")
	dialog := flag.String("dialog", "", "delete, delete-batch, clear, add, update, downloading, ready or error")
	output := flag.String("output", "", "render PNG without opening a window")
	width := flag.Int("width", 1040, "logical client width")
	height := flag.Int("height", 680, "logical client height")
	scale := flag.Float64("scale", 1.5, "PNG scale")
	flag.Parse()

	if *width <= 0 || *height <= 0 || *scale <= 0 {
		log.Fatal("dimensions and scale must be positive")
	}

	lang := appui.LanguageZh
	if *english {
		lang = appui.LanguageEn
	}

	pages := map[string]appui.View{
		"all":      appui.ViewAll,
		"active":   appui.ViewActive,
		"done":     appui.ViewDone,
		"failed":   appui.ViewFailed,
		"settings": appui.ViewSettings,
	}
	v, ok := pages[*page]
	if !ok {
		log.Fatalf("unknown page %q", *page)
	}

	now := int64(1700000000)
	var tasks []core.Task
	if *state == "found" {
		tasks = []core.Task{
			{
				ID:          "1",
				URL:         "https://mirrors.example.com/ubuntu-24.04-desktop-amd64.iso",
				Filename:    "ubuntu-24.04-desktop-amd64.iso",
				SaveDir:     "/Users/demo/Downloads",
				Protocol:    core.ProtocolHTTP,
				Status:      core.StatusDownloading,
				Size:        4_800_000_000,
				Downloaded:  2_100_000_000,
				Connections: 16,
				CreatedAt:   now,
				StartedAt:   &now,
			},
			{
				ID:         "2",
				URL:        "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
				Filename:   "BigBuckBunny",
				SaveDir:    "/Users/demo/Downloads",
				OutputDir:  "/Users/demo/Downloads/BigBuckBunny",
				Protocol:   core.ProtocolMagnet,
				Status:     core.StatusCompleted,
				Size:       370_000_000,
				Downloaded: 370_000_000,
				CreatedAt:  now - 120,
				StartedAt:  &now,
				FinishedAt: &now,
				Files: []core.TaskFile{
					{Path: "BigBuckBunny_1080p.mp4", Size: 350_000_000, Downloaded: 350_000_000},
					{Path: "subtitles/en.srt", Size: 20_000_000, Downloaded: 20_000_000},
				},
			},
			{
				ID:       "3",
				URL:      "ftp://ftp.example.com/pub/archive.tar.gz",
				Filename: "archive.tar.gz",
				SaveDir:  "/Users/demo/Downloads",
				Protocol: core.ProtocolFTP,
				Status:   core.StatusFailed,
				Size:     128_000_000,
				Error:    "HTTP 503 Service Unavailable",
			},
		}
	} else if *state != "empty" {
		log.Fatalf("unknown state %q", *state)
	}

	sh := appui.Shell{
		Language:        lang,
		View:            v,
		Version:         core.Version,
		UpdateAttention: true,
		Tasks:           tasks,
		Speeds:          map[string]uint64{"1": 24_500_000},
		Selected:        map[string]bool{},
		Settings:        core.DefaultSettings(),
	}
	if *selected && len(tasks) > 0 {
		sh.Selected["1"] = true
	}
	if *inspector && len(tasks) > 0 {
		sh.InspectorTaskID = "1"
	}
	if *clip {
		sh.ClipHint = "https://example.com/release.zip"
	}

	actions := appui.ShellActions{
		Navigate:       func(nv appui.View) { sh.View = nv },
		ToggleLanguage: func() { sh.Language = sh.Language.Toggle() },
		SetURLInput:    func(s string) { sh.URLInput = s },
		ToggleSelectTask: func(id string) {
			if sh.Selected[id] {
				delete(sh.Selected, id)
			} else {
				sh.Selected[id] = true
			}
		},
		ToggleSelectAll: func(ids []string) {
			all := len(ids) > 0
			for _, id := range ids {
				if !sh.Selected[id] {
					all = false
					break
				}
			}
			for _, id := range ids {
				if all {
					delete(sh.Selected, id)
				} else {
					sh.Selected[id] = true
				}
			}
		},
		SelectAllVisible: func(ids []string) {
			for _, id := range ids {
				sh.Selected[id] = true
			}
		},
		ClearSelection: func() { clear(sh.Selected) },
		ToggleInspector: func(id string) {
			if sh.InspectorTaskID == id {
				sh.InspectorTaskID = ""
			} else {
				sh.InspectorTaskID = id
				sh.InspectorScroll = ui.ScrollState{}
			}
		},
		CloseInspector:  func() { sh.InspectorTaskID = "" },
		DismissClipHint: func() { sh.ClipHint = "" },
	}

	renderFn := func(c *ui.Context) {
		sh.Render(c, actions)
		switch *dialog {
		case "":
		case "delete":
			d := appui.ConfirmDialog{Open: true, Language: sh.Language, Kind: appui.ConfirmRemoveTask, Filename: "ubuntu-24.04-desktop-amd64.iso"}
			d.Render(c, appui.ConfirmDialogActions{})
		case "delete-batch":
			d := appui.ConfirmDialog{Open: true, Language: sh.Language, Kind: appui.ConfirmRemoveSelectedTasks, Count: 2}
			d.Render(c, appui.ConfirmDialogActions{})
		case "clear":
			d := appui.ConfirmDialog{Open: true, Language: sh.Language, Kind: appui.ConfirmClearDone, Count: 1}
			d.Render(c, appui.ConfirmDialogActions{})
		case "add":
			d := appui.ConfirmDialog{Open: true, Language: sh.Language, Kind: appui.ConfirmAddURLs, Count: 10, Names: []string{"part1.zip", "part2.zip", "part3.zip"}, Extra: 7}
			d.Render(c, appui.ConfirmDialogActions{})
		case "update":
			u := appui.UpdateDialog{Open: true, Language: sh.Language, Status: core.UpdateStatus{Kind: core.UpdateAvailable, LatestVersion: "0.2.0", Notes: "Ported to Go + MyGo", ReleaseURL: "https://github.com/meimingqi222/quickget/releases"}, ActiveTaskCount: 1}
			u.Render(c, appui.UpdateDialogActions{})
		case "downloading":
			u := appui.UpdateDialog{Open: true, Language: sh.Language, Status: core.UpdateStatus{Kind: core.UpdateDownloading, LatestVersion: "0.2.0", Progress: core.DownloadProgress{Percent: 64}}}
			u.Render(c, appui.UpdateDialogActions{})
		case "ready":
			u := appui.UpdateDialog{Open: true, Language: sh.Language, Status: core.UpdateStatus{Kind: core.UpdateDownloaded, LatestVersion: "0.2.0"}, ActiveTaskCount: 1}
			u.Render(c, appui.UpdateDialogActions{})
		case "error":
			u := appui.UpdateDialog{Open: true, Language: sh.Language, Status: core.UpdateStatus{Kind: core.UpdateError, Message: "SHA-256 mismatch"}}
			u.Render(c, appui.UpdateDialogActions{})
		default:
			log.Fatal(fmt.Errorf("unknown dialog %q", *dialog))
		}
	}

	if *output != "" {
		f, err := os.Create(*output)
		if err != nil {
			log.Fatal(err)
		}
		err = png.Encode(f, ui.Render(renderFn, *width, *height, float32(*scale)))
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			log.Fatal(err)
		}
		return
	}

	mygo.App.WhenReady(func() {
		mygo.NewWindow(mygo.WindowOptions{Title: "QuickGet — UI Gallery", Width: *width, Height: *height, Content: ui.View(renderFn)})
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
