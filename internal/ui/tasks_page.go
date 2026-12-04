package ui

import (
	"fmt"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/quickget/internal/core"
)

func (s *Shell) renderTasksView(c *ui.Context, a ShellActions) {
	lang := s.Language
	var items []core.Task
	for _, t := range s.Tasks {
		switch s.View {
		case ViewAll:
			items = append(items, t)
		case ViewActive:
			if t.Status.IsOpen() {
				items = append(items, t)
			}
		case ViewDone:
			if t.Status == core.StatusCompleted {
				items = append(items, t)
			}
		case ViewFailed:
			if t.Status == core.StatusFailed || t.Status == core.StatusCancelled {
				items = append(items, t)
			}
		}
	}

	emptyText := ""
	switch s.View {
	case ViewAll:
		emptyText = TrEmptyAll(lang)
	case ViewActive:
		emptyText = TrEmptyActive(lang)
	case ViewDone:
		emptyText = TrEmptyDone(lang)
	case ViewFailed:
		emptyText = TrEmptyFailed(lang)
	}

	visibleIDs := make([]string, len(items))
	var selectedVisible int
	for i, t := range items {
		visibleIDs[i] = t.ID
		if s.Selected[t.ID] {
			selectedVisible++
		}
	}
	allSelected := len(visibleIDs) > 0 && selectedVisible == len(visibleIDs)
	totalSelected := len(s.Selected)

	var inspectorTarget *core.Task
	if s.InspectorTaskID != "" {
		for i := range s.Tasks {
			if s.Tasks[i].ID == s.InspectorTaskID {
				t := s.Tasks[i]
				inspectorTarget = &t
				break
			}
		}
	}

	ui.Column(c).Fill().MinWidth(0).MinHeight(0).Gap(0).Children(func() {
		ui.Row(c).Grow(1).MinHeight(0).MinWidth(0).FillWidth().Gap(0).Children(func() {
			if len(items) == 0 {
				ui.Box(c).Grow(1).MinWidth(0).FillHeight().Center().Children(func() {
					ui.Text(c, emptyText).FontSize(14).TextColor(mutedColor)
				})
			} else {
				ui.Scroll(c.Key("task-list")).Grow(1).MinHeight(0).MinWidth(0).FillWidth().FillHeight().TrackScroll(&s.TasksScroll).Transition(ui.ElementTransition{Animation: &ui.Snappy, Size: true}).Children(func() {
					ui.Column(c).FillWidth().Padding(12).Gap(8).Children(func() {
						for i := range items {
							s.renderTaskRow(c, items[i], a)
						}
					})
				})
			}
			if inspectorTarget != nil {
				s.renderTaskInspector(c, *inspectorTarget, a)
			}
		})
		s.renderToolbar(c, visibleIDs, allSelected, totalSelected, a)
	})
}

func (s *Shell) renderToolbar(c *ui.Context, visibleIDs []string, allSelected bool, totalSelected int, a ShellActions) {
	lang := s.Language
	if totalSelected > 0 {
		ids := append([]string(nil), visibleIDs...)
		ui.Row(c).FillWidth().Shrink(0).Padding(8, 16).Gap(8).AlignItems(ui.Center).Background(primaryFixed.Alpha(0.35)).BorderWidth(1, 0, 0, 0).BorderColor(primaryColor.Alpha(0.3)).Children(func() {
			toggleLabel := TrBtnSelectAll(lang)
			if allSelected {
				toggleLabel = TrBtnUnselectAll(lang)
			}
			smallButton(c, "batch-toggle-all", toggleLabel, surfLow, textColor, true, func() {
				if a.ToggleSelectAll != nil {
					a.ToggleSelectAll(ids)
				}
			})
			ui.Text(c, TrSelectedCount(lang, totalSelected)).FontSize(12).FontWeight(600).TextColor(primaryColor).Padding(0, 4)
			ui.Spacer(c)
			smallButton(c, "batch-pause", TrBtnPauseSelected(lang), surfLow, textColor, true, a.PauseSelected)
			smallButton(c, "batch-resume", TrBtnResumeSelected(lang), primaryFixed, primaryColor, true, a.ResumeSelected)
			smallButton(c, "batch-copy-links", TrBtnCopyLinks(lang), surfLow, textColor, true, a.CopySelectedURLs)
			smallButton(c, "batch-remove", TrBtnRemoveSelected(lang), errorContainer, errorColor, true, a.RequestRemoveSelected)
			smallButton(c, "batch-cancel", TrBtnCancel(lang), surfLow, mutedColor, true, a.ClearSelection)
		})
		return
	}

	pausable := s.CountPausable()
	paused := s.CountPaused()
	ids := append([]string(nil), visibleIDs...)
	canSelectAll := len(visibleIDs) > 0

	ui.Row(c).FillWidth().Shrink(0).Padding(8, 16).Gap(8).AlignItems(ui.Center).BorderWidth(1, 0, 0, 0).BorderColor(outlineVar.Alpha(0.4)).Children(func() {
		smallButton(c, "select-all-btn", TrBtnSelectAll(lang), surfLow, textColor, canSelectAll, func() {
			if a.SelectAllVisible != nil {
				a.SelectAllVisible(ids)
			}
		})
		smallButton(c, "pause-all", TrBtnPauseAll(lang), surfLow, textColor, pausable > 0, a.PauseAll)
		smallButton(c, "resume-all", TrBtnResumeAll(lang), surfLow, textColor, paused > 0, a.ResumeAll)
		ui.Spacer(c)
		smallButton(c, "clear-done", TrBtnClearDone(lang), surfLow, mutedColor, s.CountDone() > 0, a.RequestClearDone)
	})
}

func renderStatusBadge(c *ui.Context, lang Language, status core.TaskStatus) {
	bg, fg := surfHigh, mutedColor
	switch status {
	case core.StatusCompleted:
		bg, fg = okContainer, okColor
	case core.StatusDownloading, core.StatusProbing:
		bg, fg = primaryFixed, primaryColor
	case core.StatusPaused:
		bg, fg = cautionContainer, cautionColor
	case core.StatusFailed, core.StatusCancelled:
		bg, fg = errorContainer, errorColor
	}
	ui.Box(c).Shrink(0).Padding(1.5, 6).Radius(999).Background(bg).Children(func() {
		ui.Text(c, TrStatusLabel(lang, status)).FontSize(11).FontWeight(500).TextColor(fg)
	})
}

func renderProtocolBadge(c *ui.Context, proto core.Protocol) {
	ui.Box(c).Shrink(0).Padding(1.5, 5).Radius(4).Background(surfHigh).Children(func() {
		ui.Text(c, proto.Label()).FontSize(11).Bold().TextColor(mutedColor)
	})
}

func (s *Shell) renderTaskRow(c *ui.Context, t core.Task, a ShellActions) {
	lang := s.Language
	speed := s.Speeds[t.ID]
	frac := t.Fraction()
	isSelected := s.Selected[t.ID]
	isInspecting := s.InspectorTaskID == t.ID
	id := t.ID

	sizeText := "--"
	if t.Size > 0 {
		sizeText = core.FmtSize(t.Size)
	} else if t.Downloaded > 0 {
		sizeText = core.FmtSize(t.Downloaded)
	}

	bg := cardColor
	borderCol := outlineVar.Alpha(0.55)
	if isInspecting {
		bg = surfLow
		borderCol = primaryColor
	} else if isSelected {
		bg = primaryFixed.Alpha(0.4)
		borderCol = primaryColor.Alpha(0.7)
	}

	row := ui.Column(c.Key("task-"+id)).FillWidth().MinWidth(0).Padding(8, 12).Radius(8).Background(bg).Border(1, borderCol).Gap(6).Cursor(ui.CursorPointer)
	row.Children(func() {
		ui.Row(c).FillWidth().MinWidth(0).Gap(8).AlignItems(ui.Center).Children(func() {
			chk := ui.ButtonBase(c.Key("chk-" + id)).Padding(0).Shrink(0).Cursor(ui.CursorPointer)
			chk.Children(func() { renderCheckbox(c, isSelected) })
			if chk.Clicked() && a.ToggleSelectTask != nil {
				a.ToggleSelectTask(id)
			}

			inspectBtn := ui.ButtonBase(c.Key("inspect-" + id)).Grow(1).MinWidth(0).Padding(0).Gap(8).Justify(ui.Start).Cursor(ui.CursorPointer)
			inspectBtn.Children(func() {
				renderProtocolBadge(c, t.Protocol)
				renderStatusBadge(c, lang, t.Status)
				ui.Text(c, core.Truncate(t.Filename, 28)).Grow(1).MinWidth(0).FontSize(13).FontWeight(600).TextColor(textColor).SingleLine()
				if t.Status.IsActive() {
					sp := "0 B/s"
					if speed > 0 {
						sp = core.FmtSpeed(speed)
					} else if t.Status == core.StatusProbing {
						sp = pick(lang, "探测中…", "Probing…")
					}
					ui.Text(c, sp).Shrink(0).FontSize(13).FontWeight(600).TextColor(primaryColor)
				}
			})
			if inspectBtn.Clicked() && a.ToggleInspector != nil {
				a.ToggleInspector(id)
			}

			ui.Row(c).Shrink(0).Gap(4).AlignItems(ui.Center).Children(func() {
				switch t.Status {
				case core.StatusDownloading, core.StatusProbing, core.StatusQueued:
					smallButton(c, "pause-"+id, TrBtnPause(lang), surfLow, textColor, true, func() {
						if a.PauseTask != nil {
							a.PauseTask(id)
						}
					})
				case core.StatusPaused:
					smallButton(c, "resume-"+id, TrBtnResume(lang), primaryFixed, primaryColor, true, func() {
						if a.ResumeTask != nil {
							a.ResumeTask(id)
						}
					})
				case core.StatusFailed, core.StatusCancelled:
					smallButton(c, "retry-"+id, TrBtnRetry(lang), primaryFixed, primaryColor, true, func() {
						if a.ResumeTask != nil {
							a.ResumeTask(id)
						}
					})
				case core.StatusCompleted:
					smallButton(c, "open-"+id, TrBtnOpen(lang), surfLow, textColor, true, func() {
						if a.OpenTask != nil {
							a.OpenTask(id)
						}
					})
					smallButton(c, "reveal-"+id, TrBtnReveal(lang), surfLow, textColor, true, func() {
						if a.RevealTask != nil {
							a.RevealTask(id)
						}
					})
				}
				smallButton(c, "rm-"+id, TrBtnRemove(lang), surfLow, errorColor, true, func() {
					if a.RequestRemoveTask != nil {
						a.RequestRemoveTask(id)
					}
				})
			})
		})

		ui.Box(c).FillWidth().Padding(0, 0, 0, 24).Children(func() {
			fileProgress := ""
			if t.Netdisk != nil {
				switch {
				case t.Netdisk.Scanning && t.Netdisk.TotalFiles == 0:
					fileProgress = " · " + pick(lang, "正在扫描目录…", "Scanning folders…")
				case t.Netdisk.Scanning:
					fileProgress = fmt.Sprintf(" · %d/%d+ %s (%s)", t.Netdisk.CompletedFiles, t.Netdisk.TotalFiles, pick(lang, "文件", "files"), pick(lang, "扫描中", "scanning"))
				case t.Netdisk.TotalFiles > 0 && t.Netdisk.FailedFiles > 0:
					fileProgress = fmt.Sprintf(" · %d/%d %s (%d %s)", t.Netdisk.CompletedFiles, t.Netdisk.TotalFiles, pick(lang, "文件", "files"), t.Netdisk.FailedFiles, pick(lang, "失败", "failed"))
				case t.Netdisk.TotalFiles > 0:
					fileProgress = fmt.Sprintf(" · %d/%d %s", t.Netdisk.CompletedFiles, t.Netdisk.TotalFiles, pick(lang, "文件", "files"))
				}
			}
			switch t.Status {
			case core.StatusCompleted:
				parts := []string{sizeText}
				if t.Netdisk != nil && t.Netdisk.TotalFiles > 0 {
					parts = append(parts, TrDetailFiles(lang, t.Netdisk.TotalFiles))
				}
				if elapsed, ok := t.ElapsedSecs(); ok {
					parts = append(parts, fmt.Sprintf("%s %s", TrDetailDuration(lang), core.FmtDuration(elapsed)))
				}
				if avg, ok := t.AverageSpeed(); ok {
					parts = append(parts, fmt.Sprintf("%s %s", TrDetailAverageSpeed(lang), core.FmtSpeed(avg)))
				}
				if t.FinishedAt != nil {
					parts = append(parts, fmtTimestamp(*t.FinishedAt))
				}
				ui.Text(c, strings.Join(parts, " · ")).FontSize(12).TextColor(mutedColor)
			case core.StatusDownloading, core.StatusProbing:
				prog := core.FmtSize(t.Downloaded)
				if t.Size > 0 {
					prog = fmt.Sprintf("%s / %s (%.0f%%)", core.FmtSize(t.Downloaded), core.FmtSize(t.Size), frac*100)
				}
				speedStr := "0 B/s"
				if speed > 0 {
					speedStr = core.FmtSpeed(speed)
				} else if t.Status == core.StatusProbing {
					speedStr = pick(lang, "探测中…", "Probing…")
				}
				eta := ""
				if t.Size > t.Downloaded && speed > 0 {
					eta = fmt.Sprintf(" · %s %s", TrDetailDuration(lang), core.FmtEta(t.Size-t.Downloaded, speed))
				}
				ui.Text(c, fmt.Sprintf("%s%s · %s%s", prog, fileProgress, speedStr, eta)).FontSize(12).TextColor(mutedColor)
			case core.StatusPaused:
				prog := core.FmtSize(t.Downloaded)
				if t.Size > 0 {
					prog = fmt.Sprintf("%s / %s (%.0f%%)", core.FmtSize(t.Downloaded), core.FmtSize(t.Size), frac*100)
				}
				ui.Text(c, prog+fileProgress).FontSize(12).TextColor(mutedColor)
			case core.StatusFailed, core.StatusCancelled:
				errText := t.Error
				if errText == "" {
					errText = "下载失败"
				}
				ui.Text(c, fmt.Sprintf("%s%s · %s", sizeText, fileProgress, errText)).FontSize(12).TextColor(errorColor)
			case core.StatusQueued:
				ui.Text(c, fmt.Sprintf("%s%s · %s", sizeText, fileProgress, TrStatusLabel(lang, core.StatusQueued))).FontSize(12).TextColor(mutedColor)
			}
		})

		showBar := t.Status == core.StatusDownloading || t.Status == core.StatusProbing || t.Status == core.StatusPaused || t.Status == core.StatusFailed
		if showBar {
			barCol := mutedColor
			switch t.Status {
			case core.StatusDownloading, core.StatusProbing:
				barCol = primaryColor
			case core.StatusPaused:
				barCol = cautionColor
			case core.StatusFailed, core.StatusCancelled:
				barCol = errorColor
			}
			ui.Box(c).FillWidth().Padding(0, 0, 0, 24).Children(func() {
				ui.Box(c).FillWidth().Height(4).Radius(999).Clip().Background(surfHighest).Children(func() {
					ui.Box(c).FillHeight().WidthPercent(frac * 100).Radius(999).Background(barCol)
				})
			})
		}
	})
	// 卡面其余区域（状态行、进度条、留白）也算点击：第一行的按钮各自吃掉自己的
	// 点击，落在这里的则整卡开合详情面板。
	if row.Clicked() && a.ToggleInspector != nil {
		a.ToggleInspector(id)
	}
}

func (s *Shell) renderTaskInspector(c *ui.Context, t core.Task, a ShellActions) {
	lang := s.Language
	id := t.ID
	speed := s.Speeds[id]
	pathCopy := t.DestPath()

	waitingBT := t.Protocol == core.ProtocolMagnet && len(t.Files) == 0 && t.Status.IsOpen()
	var files []core.TaskFile
	if t.Protocol == core.ProtocolNetdisk {
		files = t.Files
	} else if !waitingBT {
		files = t.DisplayFiles()
	}
	isMultiFile := len(files) > 1 || t.Protocol == core.ProtocolMagnet || t.Protocol == core.ProtocolNetdisk

	// X 平移进出：整板从右缘外侧滑入/滑出。Sibling 的 Scroll 另挂 Size 过渡，
	// 让列表宽度跟它一起收放，不在第一帧跳变。
	ui.Column(c.Key("task-inspector")).Width(320).Shrink(0).FillHeight().Padding(12).Gap(0).Background(cardColor).BorderWidth(0, 0, 0, 1).BorderColor(outlineVar.Alpha(0.6)).Transition(ui.ElementTransition{
		Animation: &ui.Snappy,
		Enter:     &ui.Motion{X: 320},
		Exit:      &ui.Motion{X: 320},
	}).Children(func() {
		ui.Row(c).FillWidth().Padding(0, 0, 8, 0).AlignItems(ui.Center).Justify(ui.SpaceBetween).BorderWidth(0, 0, 1, 0).BorderColor(outlineVar.Alpha(0.5)).Children(func() {
			ui.Text(c, TrInspectorTitle(lang)).FontSize(14).Bold().TextColor(textColor)
			closeBtn := ui.ButtonBase(c.Key("inspector-close")).Padding(4).Radius(6).Cursor(ui.CursorPointer)
			if closeBtn.Hovered() {
				closeBtn.Background(surfLow)
			}
			closeBtn.Children(func() { renderCloseIcon(c, mutedColor, 12) })
			if closeBtn.Clicked() && a.CloseInspector != nil {
				a.CloseInspector()
			}
		})

		ui.Scroll(c.Key("inspector-body-" + id)).Grow(1).MinHeight(0).FillWidth().TrackScroll(&s.InspectorScroll).Children(func() {
			ui.Column(c).FillWidth().Padding(12, 0, 40, 0).Gap(12).Children(func() {
				ui.Column(c).FillWidth().Padding(12).Radius(8).Background(surfLow).Gap(8).Children(func() {
					ui.Text(c, t.Filename).FontSize(12).FontWeight(600).TextColor(textColor)
					ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
						renderProtocolBadge(c, t.Protocol)
						renderStatusBadge(c, lang, t.Status)
						if t.Status.IsActive() {
							sp := "0 B/s"
							if speed > 0 {
								sp = core.FmtSpeed(speed)
							}
							ui.Text(c, sp).FontSize(12).Bold().TextColor(primaryColor)
						} else if t.Status == core.StatusCompleted {
							if avg, ok := t.AverageSpeed(); ok {
								ui.Text(c, fmt.Sprintf("%s %s", TrDetailAverageSpeed(lang), core.FmtSpeed(avg))).FontSize(12).FontWeight(500).TextColor(okColor)
							}
						}
					})
				})

				ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
					if t.Status == core.StatusCompleted {
						smallButton(c, "inspector-open", TrBtnOpen(lang), primaryColor, onPrimary, true, func() {
							if a.OpenTask != nil {
								a.OpenTask(id)
							}
						})
					}
					smallButton(c, "inspector-reveal", TrBtnReveal(lang), surfLow, textColor, true, func() {
						if a.RevealTask != nil {
							a.RevealTask(id)
						}
					})
				})

				ui.Column(c).FillWidth().Padding(12).Radius(8).Border(1, outlineVar.Alpha(0.4)).Background(cardColor).Gap(6).Children(func() {
					sizeDisplay := core.FmtSize(t.Downloaded)
					if t.Size > 0 {
						sizeDisplay = fmt.Sprintf("%s / %s", core.FmtSize(t.Downloaded), core.FmtSize(t.Size))
					}
					inspectorItem(c, TrDetailSize(lang), sizeDisplay)
					if t.Status.IsActive() {
						sp := "0 B/s"
						if speed > 0 {
							sp = core.FmtSpeed(speed)
						}
						inspectorItem(c, TrDetailSpeed(lang), sp)
					}
					if t.Connections > 0 {
						inspectorItem(c, TrDetailThreads(lang), TrDetailThreadsVal(lang, t.Connections))
					}
					if t.CreatedAt > 0 {
						inspectorItem(c, TrDetailCreated(lang), fmtTimestamp(t.CreatedAt))
					}
					if t.StartedAt != nil {
						inspectorItem(c, TrDetailStarted(lang), fmtTimestamp(*t.StartedAt))
					}
					if t.FinishedAt != nil {
						inspectorItem(c, TrDetailFinished(lang), fmtTimestamp(*t.FinishedAt))
					}
					if elapsed, ok := t.ElapsedSecs(); ok {
						inspectorItem(c, TrDetailDuration(lang), core.FmtDuration(elapsed))
					}
					if avg, ok := t.AverageSpeed(); ok {
						inspectorItem(c, TrDetailAverageSpeed(lang), core.FmtSpeed(avg))
					}
					if t.Protocol == core.ProtocolMagnet && (t.Status.IsActive() || t.Status == core.StatusPaused || !t.Peers.IsIdle()) {
						inspectorItem(c, TrDetailPeersLabel(lang), TrDetailPeers(lang, t.Peers))
					}
				})

				if t.Error != "" {
					errCopy := t.Error
					ui.Column(c).FillWidth().Padding(8).Radius(6).Background(errorContainer).Border(1, errorColor.Alpha(0.4)).Gap(3).Children(func() {
						ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
							ui.Text(c, TrDetailError(lang)).FontSize(12).Bold().TextColor(errorColor)
							copyErrBtn := ui.ButtonBase(c.Key("copy-btn-error")).Padding(0).Cursor(ui.CursorPointer)
							copyErrBtn.Children(func() {
								ui.Text(c, TrBtnCopyError(lang)).FontSize(12).FontWeight(500).TextColor(errorColor)
							})
							if copyErrBtn.Clicked() && a.CopyText != nil {
								a.CopyText(errCopy, TrCopiedToClipboard(lang))
							}
						})
						ui.Text(c, errCopy).FontSize(12).TextColor(errorColor)
					})
				}

				inspectorBlock(c, "url", TrDetailURL(lang), t.URL, TrBtnCopyLink(lang), lang, a)
				inspectorBlock(c, "save", TrDetailSave(lang), pathCopy, TrBtnCopyPath(lang), lang, a)
				if t.Referer != "" {
					inspectorBlock(c, "referer", TrDetailReferer(lang), t.Referer, TrBtnCopyLink(lang), lang, a)
				}
				if t.UserAgent != "" {
					inspectorBlock(c, "ua", TrDetailUserAgent(lang), t.UserAgent, TrBtnCopyLink(lang), lang, a)
				}

				if waitingBT {
					ui.Text(c, TrDetailWaiting(lang)).FontSize(12).TextColor(mutedColor)
				} else if isMultiFile {
					totalFilesCount := len(files)
					if t.Netdisk != nil && t.Netdisk.TotalFiles > totalFilesCount {
						totalFilesCount = t.Netdisk.TotalFiles
					}
					filesTitle := TrDetailFiles(lang, totalFilesCount)
					if t.Netdisk != nil && t.Netdisk.TotalFiles > 0 {
						filesTitle = fmt.Sprintf("%s (%s %d/%d)", filesTitle, pick(lang, "已完成", "done"), t.Netdisk.CompletedFiles, t.Netdisk.TotalFiles)
						if t.Netdisk.FailedFiles > 0 {
							filesTitle += fmt.Sprintf(" · %d %s", t.Netdisk.FailedFiles, pick(lang, "失败", "failed"))
						}
					}
					ui.Text(c, filesTitle).FontSize(12).FontWeight(600).TextColor(mutedColor)
					const maxVisibleFiles = 100
					shown := files
					if len(shown) > maxVisibleFiles {
						shown = shown[:maxVisibleFiles]
					}
					ui.Scroll(c.Key("inspector-files-" + id)).FillWidth().MaxHeight(180).TrackScroll(&s.FilesScroll).Children(func() {
						ui.Column(c).FillWidth().Gap(2).Children(func() {
							for i, f := range shown {
								filePath := f.Path
								sizeTxt := ""
								if f.Size > 0 {
									sizeTxt = core.FmtSize(f.Size)
								}
								key := fmt.Sprintf("inspector-file-%s-%d", id, i)
								if t.Protocol == core.ProtocolNetdisk {
									key = "inspector-file-" + id + "-" + filePath
								}
								fBtn := ui.ButtonBase(c.Key(key)).FillWidth().Padding(3, 8).Radius(6).Background(surfLow).Justify(ui.SpaceBetween).Cursor(ui.CursorPointer)
								if fBtn.Hovered() {
									fBtn.Background(surfColor)
								}
								fBtn.Children(func() {
									if t.Protocol == core.ProtocolNetdisk {
										renderNetdiskFileProgress(c, lang, t.Status, f)
										return
									}
									ui.Text(c, filePath).Grow(1).MinWidth(0).FontSize(12).TextColor(textColor).SingleLine()
									if sizeTxt != "" {
										ui.Text(c, sizeTxt).Shrink(0).FontSize(12).TextColor(mutedColor)
									}
								})
								if fBtn.Clicked() && a.RevealTaskFile != nil {
									a.RevealTaskFile(id, filePath)
								}
							}
							if totalFilesCount > len(shown) {
								ui.Text(c, pick(lang,
									fmt.Sprintf("显示 %d 个文件，共 %d 个", len(shown), totalFilesCount),
									fmt.Sprintf("Showing %d of %d files", len(shown), totalFilesCount),
								)).FontSize(11).TextColor(mutedColor).Padding(4, 8)
							}
						})
					})
				}
			})
		})
	})
}

func renderNetdiskFileProgress(c *ui.Context, lang Language, taskStatus core.TaskStatus, file core.TaskFile) {
	label, color := pick(lang, "待下载", "Pending"), mutedColor
	switch file.Status {
	case "downloading":
		label, color = TrStatusLabel(lang, core.StatusDownloading), primaryColor
		if taskStatus == core.StatusPaused {
			label, color = TrStatusLabel(lang, core.StatusPaused), cautionColor
		}
	case "completed":
		label, color = TrStatusLabel(lang, core.StatusCompleted), okColor
	case "failed":
		label, color = TrStatusLabel(lang, core.StatusFailed), errorColor
	case "pending":
		if file.Downloaded > 0 && taskStatus == core.StatusPaused {
			label, color = TrStatusLabel(lang, core.StatusPaused), cautionColor
		}
	default:
		if taskStatus == core.StatusCompleted {
			label, color = TrStatusLabel(lang, core.StatusCompleted), okColor
			file.Downloaded = max(file.Downloaded, file.Size)
		} else {
			label = pick(lang, "状态未知", "Status unknown")
		}
	}
	bytes := core.FmtSize(file.Downloaded)
	if file.Size > 0 {
		bytes += " / " + core.FmtSize(file.Size)
	}
	ui.Column(c).FillWidth().Gap(2).Children(func() {
		ui.Text(c, file.Path).FillWidth().MinWidth(0).FontSize(12).TextColor(textColor).SingleLine()
		ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, label).FontSize(11).TextColor(color)
			ui.Text(c, bytes).FontSize(11).TextColor(mutedColor)
		})
		if file.Size > 0 && file.Downloaded > 0 {
			ratio := float32(min(file.Size, file.Downloaded)) / float32(file.Size)
			ui.Box(c).FillWidth().Height(3).Radius(3).Background(surfHigh).Children(func() {
				ui.Box(c).FillHeight().WidthPercent(ratio * 100).Radius(3).Background(color)
			})
		}
	})
}

func inspectorItem(c *ui.Context, label, value string) {

	ui.Row(c).FillWidth().Gap(8).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
		ui.Text(c, label).Shrink(0).FontSize(12).TextColor(mutedColor)
		ui.Text(c, value).Grow(1).MinWidth(0).FontSize(12).FontWeight(500).TextColor(textColor).SingleLine()
	})
}

func inspectorBlock(c *ui.Context, key, label, content, copyLabel string, lang Language, a ShellActions) {
	ui.Column(c).FillWidth().Gap(2).Children(func() {
		ui.Row(c).FillWidth().AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			ui.Text(c, label).FontSize(12).FontWeight(600).TextColor(mutedColor)
			if copyLabel != "" {
				btn := ui.ButtonBase(c.Key("copy-btn-" + key)).Padding(0).Cursor(ui.CursorPointer)
				btn.Children(func() {
					ui.Text(c, copyLabel).FontSize(12).TextColor(primaryColor)
				})
				if btn.Clicked() && a.CopyText != nil {
					a.CopyText(content, TrCopiedToClipboard(lang))
				}
			}
		})
		ui.Box(c).FillWidth().Padding(8).Radius(6).Background(surfLow).Children(func() {
			ui.Text(c, content).FontSize(12).TextColor(textColor)
		})
	})
}

func fmtTimestamp(secs int64) string {
	if secs <= 0 {
		return "--"
	}
	return time.Unix(secs, 0).Local().Format("2006-01-02 15:04:05")
}
