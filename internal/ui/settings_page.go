package ui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/quickget/internal/core"
)

func (s *Shell) renderSettingsView(c *ui.Context, a ShellActions) {
	lang := s.Language
	folder := s.Settings.SaveDir
	conn := s.Settings.ConnectionsClamped()
	conc := s.Settings.MaxConcurrentClamped()
	limitKiB := s.Settings.DownloadLimitKiB()
	proxy := s.Settings.Proxy()
	if proxy == "" {
		proxy = TrOff(lang)
	}
	ver := s.Version
	if ver == "" {
		ver = core.Version
	}
	if !strings.HasPrefix(ver, "v") {
		ver = "v" + ver
	}

	ui.Scroll(c.Key("settings-scroll")).Fill().MinHeight(0).MinWidth(0).TrackScroll(&s.SettingsScroll).Children(func() {
		ui.Column(c).FillWidth().Padding(24, 32).Gap(20).Children(func() {
			ui.Text(c, TrViewSettings(lang)).FontSize(20).Bold().TextColor(textColor)

			// 1. 下载与存储
			settingsSection(c, TrSettingsSecDownload(lang), func() {
				settingRow(c, TrSettingsFolder(lang), folder, false, func() {
					ghostButton(c, "browse-dir", TrBtnBrowse(lang), true, a.PickSaveDir)
				})
				settingRow(c, TrSettingsConc(lang), "", false, func() {
					stepper(c, "conc", conc, 1, 8, a.SetMaxConcurrent)
				})
				settingRow(c, TrSettingsConn(lang), "", true, func() {
					stepper(c, "conn", conn, 1, 64, a.SetConnections)
				})
			})

			// 2. 网络与传输
			settingsSection(c, TrSettingsSecNetwork(lang), func() {
				settingRow(c, TrSettingsLimit(lang), TrSettingsLimitSub(lang), false, func() {
					stepper(c, "limit", limitKiB, 0, 100_000, a.SetDownloadLimitKiB)
				})
				settingRow(c, TrSettingsProxy(lang), proxy, true, func() {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						ghostButton(c, "proxy-paste", TrBtnPaste(lang), true, a.SetProxyFromClipboard)
						ghostButton(c, "proxy-clear", TrBtnClear(lang), s.Settings.Proxy() != "", a.ClearProxy)
					})
				})
			})

			// 3. 常规与偏好
			settingsSection(c, TrSettingsSecGeneral(lang), func() {
				clipOn := s.Settings.WatchClipboard
				settingRow(c, TrSettingsClip(lang), TrSettingsClipSub(lang), false, func() {
					lbl, bg, fg := TrOff(lang), surfColor, mutedColor
					if clipOn {
						lbl, bg, fg = TrOn(lang), primaryFixed, primaryColor
					}
					smallButton(c, "clip-toggle", lbl, bg, fg, true, a.ToggleWatchClipboard)
				})
				autoOn := s.Settings.AutoCheckUpdates
				settingRow(c, TrUpdateAutoCheck(lang), TrUpdateAutoCheckSub(lang), false, func() {
					lbl, bg, fg := TrOff(lang), surfColor, mutedColor
					if autoOn {
						lbl, bg, fg = TrOn(lang), primaryFixed, primaryColor
					}
					smallButton(c, "auto-update-toggle", lbl, bg, fg, true, a.ToggleAutoCheckUpdate)
				})
				settingRow(c, TrSettingsLang(lang), "", true, func() {
					smallButton(c, "lang-settings", lang.ShortName(), primaryFixed, primaryColor, true, a.ToggleLanguage)
				})
			})

			// 4. 关于与说明
			ui.Column(c).FillWidth().MaxWidth(720).Padding(14).Radius(12).Background(surfLow).Border(1, outlineVar.Alpha(0.45)).Gap(8).Children(func() {
				ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						ui.Text(c, TrSettingsSecAbout(lang)).FontSize(12).FontWeight(600).TextColor(textColor)
						ui.Text(c, ver).FontSize(12).TextColor(mutedColor)
					})
					checkLabel := TrUpdateCheck(lang)
					if s.UpdateChecking {
						checkLabel = TrUpdateChecking(lang)
					}
					ghostButton(c, "check-update-btn", checkLabel, !s.UpdateChecking, a.CheckForUpdatesManual)
				})
				ui.Text(c, TrSettingsBlurb(lang)).FontSize(12).TextColor(mutedColor)
				ui.Text(c, TrSettingsExt(lang)).FontSize(12).TextColor(mutedColor)
			})
		})
	})
}

func settingsSection(c *ui.Context, title string, rows func()) {
	ui.Column(c).FillWidth().MaxWidth(720).Gap(6).Children(func() {
		ui.Text(c, title).FontSize(12).FontWeight(600).TextColor(mutedColor).Padding(0, 4)
		ui.Column(c).FillWidth().Radius(12).Clip().Background(cardColor).Border(1, outlineVar.Alpha(0.5)).Gap(0).Children(rows)
	})
}

func settingRow(c *ui.Context, label, subtitle string, isLast bool, right func()) {
	row := ui.Row(c).FillWidth().Padding(10, 16).Gap(16).AlignItems(ui.Center).Justify(ui.SpaceBetween)
	if !isLast {
		row.BorderWidth(0, 0, 1, 0).BorderColor(outlineVar.Alpha(0.35))
	}
	row.Children(func() {
		ui.Column(c).Grow(1).MinWidth(0).Gap(2).Children(func() {
			ui.Text(c, label).FontSize(14).FontWeight(500).TextColor(textColor)
			if subtitle != "" {
				ui.Text(c, subtitle).FontSize(12).TextColor(mutedColor).SingleLine()
			}
		})
		ui.Row(c).Shrink(0).AlignItems(ui.Center).Justify(ui.End).Children(right)
	})
}

func stepper(c *ui.Context, key string, value, minVal, maxVal uint32, onChange func(uint32)) {
	var down uint32
	if value > minVal {
		down = max(value-1, minVal)
	} else {
		down = minVal
	}
	up := min(value+1, maxVal)
	ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
		smallButton(c, fmt.Sprintf("step-down-%s-%d", key, value), "−", surfColor, textColor, value > minVal, func() {
			if onChange != nil {
				onChange(down)
			}
		})
		ui.Box(c).MinWidth(36).Padding(0, 4).Center().Children(func() {
			ui.Text(c, fmt.Sprint(value)).FontSize(14).FontWeight(600).TextColor(textColor)
		})
		smallButton(c, fmt.Sprintf("step-up-%s-%d", key, value), "+", surfColor, textColor, value < maxVal, func() {
			if onChange != nil {
				onChange(up)
			}
		})
	})
}
