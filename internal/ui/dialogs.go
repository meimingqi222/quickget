package ui

import (
	"fmt"
	"math"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/quickget/internal/core"
)

const BulkPreviewLimit = 8

type ConfirmKind uint8

const (
	ConfirmRemoveTask ConfirmKind = iota
	ConfirmRemoveSelectedTasks
	ConfirmClearDone
	ConfirmAddURLs
	ConfirmAddCaptures
)

type ConfirmDialog struct {
	Open     bool
	Language Language
	Kind     ConfirmKind
	Filename string
	Count    int
	Names    []string
	Extra    int
	Scroll   ui.ScrollState
}

type ConfirmDialogActions struct {
	Cancel  func()
	Confirm func()
}

func BulkPreview(names []string) ([]string, int) {
	if len(names) <= BulkPreviewLimit {
		return append([]string(nil), names...), 0
	}
	return append([]string(nil), names[:BulkPreviewLimit]...), len(names) - BulkPreviewLimit
}

func PreviewNameForURL(u string) string {
	proto := core.DetectProtocol(u)
	var raw string
	switch proto {
	case core.ProtocolHLS:
		raw = core.DefaultHLSFilename(u)
	case core.ProtocolMagnet:
		raw = core.FilenameFromSource(u)
	default:
		raw = core.FilenameFromURL(u)
	}
	return core.Truncate(raw, 56)
}

func PreviewNameForJob(job core.CaptureJob) string {
	if t := strings.TrimSpace(job.Filename); t != "" {
		return core.Truncate(t, 56)
	}
	return PreviewNameForURL(job.URL)
}

func dialogFrame(c *ui.Context, key, title string, width float32, body func()) {
	w, h := c.Size()
	ui.Overlay(c.Key(key), func() {
		back := ui.Box(c).Absolute().Left(0).Top(0).Right(0).Bottom(0).Center().Background(ui.RGBA(0, 0, 0, 0.45)).Modal()
		back.OverlayShortcut(0, ui.KeyEscape)
		back.Children(func() {
			ui.Column(c).Role(ui.RoleDialog).Label(title).Width(width).MaxWidth(max(float32(0), w-32)).MaxHeight(max(float32(0), h-32)).Padding(20).Gap(12).Radius(16).Background(cardColor).Border(1, outlineVar.Alpha(0.5)).Shadow(0, 10, 30, 0, ui.RGBA(0, 0, 0, 0.3)).Children(body)
		})
	})
}

func (d *ConfirmDialog) Render(c *ui.Context, a ConfirmDialogActions) {
	if !d.Open {
		return
	}
	lang := d.Language
	var title, body, action string
	danger := true
	switch d.Kind {
	case ConfirmRemoveTask:
		title = TrConfirmDeleteTitle(lang)
		body = TrConfirmDeleteBody(lang, core.Truncate(d.Filename, 48))
		action = TrConfirmDeleteAction(lang)
	case ConfirmRemoveSelectedTasks:
		title = TrConfirmRemoveSelectedTitle(lang, d.Count)
		body = TrConfirmRemoveSelectedBody(lang, d.Count)
		action = TrConfirmDeleteAction(lang)
	case ConfirmClearDone:
		title = TrConfirmClearTitle(lang)
		body = TrConfirmClearBody(lang, d.Count)
		action = TrConfirmClearAction(lang)
	case ConfirmAddURLs, ConfirmAddCaptures:
		title = TrConfirmAddTitle(lang, d.Count)
		body = TrConfirmAddBody(lang, d.Count)
		action = TrConfirmAddAction(lang)
		danger = false
	}
	okBg := primaryColor
	if danger {
		okBg = errorColor
	}

	dialogFrame(c, "confirm-dialog", title, 440, func() {
		ui.Text(c, title).FontSize(15).FontWeight(600).TextColor(textColor)
		ui.Text(c, body).FontSize(13).TextColor(mutedColor)
		if len(d.Names) > 0 {
			ui.Scroll(c.Key("confirm-add-list")).FillWidth().MaxHeight(180).TrackScroll(&d.Scroll).Children(func() {
				ui.Column(c).FillWidth().Gap(2).Children(func() {
					for _, name := range d.Names {
						ui.Text(c, name).FontSize(12).TextColor(textColor)
					}
					if d.Extra > 0 {
						ui.Text(c, TrConfirmAddMore(lang, d.Extra)).FontSize(12).TextColor(mutedColor)
					}
				})
			})
		}
		ui.Row(c).FillWidth().Gap(8).Justify(ui.End).Padding(4, 0, 0, 0).Children(func() {
			ghostButton(c, "confirm-cancel", TrBtnCancel(lang), true, a.Cancel)
			smallButton(c, "confirm-ok", action, okBg, onPrimary, true, a.Confirm)
		})
	})
}

type UpdateDialog struct {
	Open            bool
	Language        Language
	Status          core.UpdateStatus
	ActiveTaskCount int
}

type UpdateDialogActions struct {
	Dismiss     func()
	SkipVersion func()
	OpenRelease func(url string)
	Primary     func()
}

func (d UpdateDialog) Render(c *ui.Context, a UpdateDialogActions) {
	if !d.Open {
		return
	}
	lang := d.Language
	status := d.Status

	title := TrUpdateChecking(lang)
	body := ""
	primaryLabel := TrUpdateLater(lang)
	primaryEnabled := false

	switch status.Kind {
	case core.UpdateAvailable:
		title = "v" + status.LatestVersion
		if strings.TrimSpace(status.Notes) == "" {
			body = status.ReleaseURL
		} else {
			body = core.Truncate(strings.TrimSpace(status.Notes), 280)
		}
		primaryLabel = TrUpdateDownload(lang)
		primaryEnabled = true
	case core.UpdateDownloading:
		p := status.Progress.Percent
		if math.IsNaN(float64(p)) || math.IsInf(float64(p), 0) {
			p = 0
		}
		p = min(max(p, 0), 100)
		title = TrUpdateDownloading(lang)
		body = fmt.Sprintf("%.0f%%", p)
		primaryLabel = TrUpdateDownloading(lang)
	case core.UpdateVerifying:
		title = TrUpdateVerifying(lang)
		primaryLabel = TrUpdateVerifying(lang)
	case core.UpdateDownloaded:
		title = "v" + status.LatestVersion
		body = TrUpdateReadyHint(lang)
		primaryLabel = TrUpdateRestartInstall(lang)
		primaryEnabled = true
	case core.UpdateInstalling:
		title = TrUpdateInstalling(lang)
		primaryLabel = TrUpdateInstalling(lang)
	case core.UpdateError:
		title = TrUpdateFailed(lang)
		body = status.Message
		primaryLabel = TrUpdateRetry(lang)
		primaryEnabled = true
	}

	showSkip := status.Kind == core.UpdateAvailable
	releaseURL := ""
	if status.Kind == core.UpdateAvailable || status.Kind == core.UpdateDownloading {
		releaseURL = status.ReleaseURL
	}

	dialogFrame(c, "update-dialog", TrUpdateDialogTitle(lang), 460, func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Column(c).Gap(2).Children(func() {
				ui.Text(c, TrUpdateDialogTitle(lang)).FontSize(18).Bold().TextColor(textColor)
				ui.Text(c, title).FontSize(12).FontWeight(600).TextColor(primaryColor)
			})
			closeBtn := ui.ButtonBase(c.Key("update-close")).Padding(4).Radius(6).Cursor(ui.CursorPointer)
			if closeBtn.Hovered() {
				closeBtn.Background(surfLow)
			}
			closeBtn.Children(func() { renderCloseIcon(c, mutedColor, 14) })
			if closeBtn.Clicked() && a.Dismiss != nil {
				a.Dismiss()
			}
		})

		if status.Kind == core.UpdateDownloading {
			p := min(max(status.Progress.Percent, 0), 100)
			ui.Box(c).FillWidth().Height(6).Radius(999).Clip().Background(surfHigh).Children(func() {
				ui.Box(c).FillHeight().WidthPercent(p).Background(primaryColor)
			})
		}

		if d.ActiveTaskCount > 0 {
			ui.Box(c).FillWidth().Padding(10).Radius(8).Background(cautionContainer).Children(func() {
				ui.Text(c, TrUpdateActiveTasksWarn(lang, d.ActiveTaskCount)).FontSize(12).TextColor(cautionColor)
			})
		}

		if body != "" {
			ui.Box(c).FillWidth().MaxHeight(140).Clip().Padding(12).Radius(12).Background(surfLow).Children(func() {
				ui.Text(c, body).FontSize(12).TextColor(mutedColor)
			})
		}

		ui.Column(c).FillWidth().Gap(12).Padding(8, 0, 0, 0).Children(func() {
			if showSkip || releaseURL != "" {
				ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Children(func() {
					if showSkip {
						ghostButton(c, "update-skip", TrUpdateSkip(lang), true, a.SkipVersion)
					}
					if releaseURL != "" {
						u := releaseURL
						ghostButton(c, "update-url", "Release Notes", true, func() {
							if a.OpenRelease != nil {
								a.OpenRelease(u)
							}
						})
					}
				})
			}
			ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Justify(ui.End).Children(func() {
				ghostButton(c, "update-later", TrUpdateLater(lang), true, a.Dismiss)
				primaryButton(c, "update-action", primaryLabel, primaryEnabled, a.Primary)
			})
		})
	})
}
