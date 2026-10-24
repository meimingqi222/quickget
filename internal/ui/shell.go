package ui

import (
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/quickget/internal/core"
)

type Shell struct {
	Language        Language
	View            View
	Version         string
	UpdateAttention bool
	UpdateChecking  bool
	URLInput        string
	ClipHint        string
	StatusText      string
	Tasks           []core.Task
	Speeds          map[string]uint64
	InFlightPaused  map[string]bool
	Selected        map[string]bool
	InspectorTaskID string
	Settings        core.Settings

	TasksScroll     ui.ScrollState
	InspectorScroll ui.ScrollState
	FilesScroll     ui.ScrollState
	SettingsScroll  ui.ScrollState
}

type ShellActions struct {
	Navigate              func(View)
	ToggleLanguage        func()
	OpenUpdateDialog      func()
	SetURLInput           func(string)
	SubmitURL             func()
	PasteClipboard        func()
	AcceptClipHint        func()
	DismissClipHint       func()
	ToggleSelectTask      func(id string)
	SelectAllVisible      func(ids []string)
	ToggleSelectAll       func(ids []string)
	ClearSelection        func()
	ToggleInspector       func(id string)
	CloseInspector        func()
	PauseTask             func(id string)
	ResumeTask            func(id string)
	OpenTask              func(id string)
	RevealTask            func(id string)
	RevealTaskFile        func(id, filePath string)
	RequestRemoveTask     func(id string)
	PauseAll              func()
	ResumeAll             func()
	RequestClearDone      func()
	PauseSelected         func()
	ResumeSelected        func()
	CopySelectedURLs      func()
	RequestRemoveSelected func()
	CopyText              func(text, notice string)
	PickSaveDir           func()
	SetMaxConcurrent      func(uint32)
	SetConnections        func(uint32)
	SetDownloadLimitKiB   func(uint32)
	SetProxyFromClipboard func()
	ClearProxy            func()
	ToggleWatchClipboard  func()
	ToggleAutoCheckUpdate func()
	CheckForUpdatesManual func()
}

func (s *Shell) CountActive() int {
	var n int
	for _, t := range s.Tasks {
		if t.Status.IsOpen() {
			n++
		}
	}
	return n
}

func (s *Shell) CountDone() int {
	var n int
	for _, t := range s.Tasks {
		if t.Status == core.StatusCompleted {
			n++
		}
	}
	return n
}

func (s *Shell) CountFailed() int {
	var n int
	for _, t := range s.Tasks {
		if t.Status == core.StatusFailed || t.Status == core.StatusCancelled {
			n++
		}
	}
	return n
}

func (s *Shell) CountPausable() int {
	var n int
	for _, t := range s.Tasks {
		if t.Status == core.StatusQueued || t.Status == core.StatusProbing || t.Status == core.StatusDownloading {
			n++
		}
	}
	return n
}

func (s *Shell) CountPaused() int {
	var n int
	for _, t := range s.Tasks {
		if t.Status == core.StatusPaused {
			n++
			continue
		}
		if (t.Status == core.StatusProbing || t.Status == core.StatusDownloading) && s.InFlightPaused[t.ID] {
			n++
		}
	}
	return n
}

func (s *Shell) Render(c *ui.Context, a ShellActions) {
	c.SetTheme(theme())
	lang := s.Language
	status := s.StatusText
	if status == "" {
		status = TrStatusReady(lang)
	}
	ui.Column(c).Fill().MinWidth(0).Gap(0).Background(bgColor).TextColor(textColor).Children(func() {
		ui.Row(c).Grow(1).MinHeight(0).MinWidth(0).FillWidth().Gap(0).Children(func() {
			s.renderSidebar(c, a)
			ui.Column(c).Grow(1).MinWidth(0).FillHeight().Gap(0).Background(cardColor).Children(func() {
				s.renderURLBar(c, a)
				if s.ClipHint != "" {
					s.renderClipBanner(c, a)
				}
				ui.Column(c).Grow(1).MinHeight(0).MinWidth(0).FillWidth().Gap(0).Children(func() {
					if s.View == ViewSettings {
						s.renderSettingsView(c, a)
					} else {
						s.renderTasksView(c, a)
					}
				})
			})
		})
		ui.Box(c).FillWidth().Shrink(0).Padding(4, 32).Background(bgColor).BorderWidth(1, 0, 0, 0).BorderColor(outlineVar.Alpha(0.6)).Children(func() {
			ui.Text(c, status).FontSize(12).TextColor(mutedColor)
		})
	})
}

func (s *Shell) renderSidebar(c *ui.Context, a ShellActions) {
	lang := s.Language
	ver := s.Version
	if ver == "" {
		ver = core.Version
	}
	if !strings.HasPrefix(ver, "v") {
		ver = "v" + ver
	}
	navItem := func(v View, count int) {
		active := s.View == v
		fg := mutedColor
		if active {
			fg = primaryColor
		}
		btn := ui.ButtonBase(c.Key(fmt.Sprintf("nav-%d", v))).FillWidth().Height(44).Padding(0, 12).Radius(12).Gap(12).Justify(ui.Start).Cursor(ui.CursorPointer)
		if active {
			btn.Background(primaryFixed)
		} else if btn.Hovered() {
			btn.Background(surfLow)
		}
		btn.Children(func() {
			ui.Box(c).Size(24, 24).Shrink(0).Center().Children(func() {
				renderViewIcon(c, v, fg, 16)
			})
			weight := 500
			if active {
				weight = 700
			}
			ui.Text(c, v.Title(lang)).Grow(1).FontSize(14).FontWeight(weight).TextColor(fg)
			if count > 0 && v != ViewSettings {
				badgeBg, badgeFg := surfHigh, mutedColor
				if active {
					badgeBg, badgeFg = primaryColor, onPrimary
				}
				ui.Box(c).Padding(1, 8).Radius(999).Background(badgeBg).Children(func() {
					ui.Text(c, fmt.Sprint(count)).FontSize(11).TextColor(badgeFg)
				})
			}
		})
		if btn.Clicked() && a.Navigate != nil {
			a.Navigate(v)
		}
	}

	ui.Column(c).Width(196).Shrink(0).FillHeight().Padding(16, 12).Gap(4).Background(bgColor).BorderWidth(0, 1, 0, 0).BorderColor(outlineVar.Alpha(0.6)).Children(func() {
		ui.Row(c).FillWidth().Padding(0, 8, 16, 8).Gap(8).AlignItems(ui.Center).Children(func() {
			ui.Image(c, appLogo).Size(28, 28).Shrink(0)
			ui.Text(c, TrApp(lang)).FontSize(16).Bold().TextColor(textColor)
		})
		navItem(ViewAll, len(s.Tasks))
		navItem(ViewActive, s.CountActive())
		navItem(ViewDone, s.CountDone())
		navItem(ViewFailed, s.CountFailed())
		ui.Spacer(c)
		navItem(ViewSettings, 0)
		ui.Row(c).FillWidth().Padding(8, 4, 0, 4).AlignItems(ui.Center).Justify(ui.SpaceBetween).Children(func() {
			verBtn := ui.ButtonBase(c.Key("sidebar-version-badge")).Padding(2, 4).Gap(6).Cursor(ui.CursorPointer)
			verBtn.Children(func() {
				ui.Text(c, ver).FontSize(12).TextColor(mutedColor)
				if s.UpdateAttention {
					ui.Box(c).Size(6, 6).Radius(999).Background(primaryColor)
				}
			})
			if verBtn.Clicked() && a.OpenUpdateDialog != nil {
				a.OpenUpdateDialog()
			}
			langBtn := ui.ButtonBase(c.Key("lang-toggle")).Padding(2, 8).Radius(999).Background(surfColor).Cursor(ui.CursorPointer)
			if langBtn.Hovered() {
				langBtn.Background(surfHigh)
			}
			langBtn.Children(func() {
				ui.Text(c, lang.ShortName()).FontSize(12).FontWeight(600).TextColor(mutedColor)
			})
			if langBtn.Clicked() && a.ToggleLanguage != nil {
				a.ToggleLanguage()
			}
		})
	})
}

func (s *Shell) renderURLBar(c *ui.Context, a ShellActions) {
	lang := s.Language
	val := s.URLInput
	canAdd := strings.TrimSpace(val) != ""

	ui.Row(c).FillWidth().Shrink(0).Padding(12, 20).Gap(12).AlignItems(ui.Center).Background(cardColor).BorderWidth(0, 0, 1, 0).BorderColor(outlineVar.Alpha(0.55)).Children(func() {
		ui.Row(c.Key("url-bar")).Grow(1).MinWidth(0).Height(40).Padding(0, 12).Gap(8).AlignItems(ui.Center).Radius(999).Background(surfLow).Border(1, outlineVar.Alpha(0.6)).Children(func() {
			renderLinkIcon(c, outlineColor, 16)
			placeholder := TrURLPlaceholder(lang)
			input := ui.TextInput(c.Key("url-input"), &val).Grow(1).MinWidth(0).FillHeight().Padding(0).FontSize(14).Background(ui.Transparent).Border(0, ui.Transparent).Placeholder(placeholder).Label(placeholder)
			if input.Changed() && a.SetURLInput != nil {
				a.SetURLInput(val)
			}
			input.OnTextKey(func(k ui.TextKey) bool {
				if k.Mods != 0 {
					return false
				}
				switch k.Key {
				case ui.KeyEscape:
					k.SetText("")
					if a.SetURLInput != nil {
						a.SetURLInput("")
					}
					return true
				case ui.KeyEnter:
					if a.SubmitURL != nil {
						a.SubmitURL()
					}
					return true
				}
				return false
			})
			if val != "" {
				clearBtn := ui.ButtonBase(c.Key("url-clear")).Padding(2, 4).Radius(999).Cursor(ui.CursorPointer)
				fg := outlineColor
				if clearBtn.Hovered() {
					fg = errorColor
				}
				clearBtn.Children(func() {
					ui.Text(c, "✕").FontSize(12).TextColor(fg)
				})
				if clearBtn.Clicked() && a.SetURLInput != nil {
					a.SetURLInput("")
				}
			}
		})
		ghostButton(c, "paste-btn", TrBtnPaste(lang), true, a.PasteClipboard)
		primaryButton(c, "add-btn", TrBtnAdd(lang), canAdd, a.SubmitURL)
	})
}

func (s *Shell) renderClipBanner(c *ui.Context, a ShellActions) {
	lang := s.Language
	n := len(core.ExtractURLs(s.ClipHint))
	hintText := TrClipboardHint(lang)
	if n > 1 {
		hintText = TrClipboardHintN(lang, n)
	}
	ui.Row(c).FillWidth().Shrink(0).Padding(8, 20).Gap(12).AlignItems(ui.Center).Background(primaryFixed).Children(func() {
		ui.Text(c, hintText).Grow(1).MinWidth(0).FontSize(13).TextColor(primaryColor)
		smallButton(c, "clip-yes", TrBtnAdd(lang), primaryColor, onPrimary, true, a.AcceptClipHint)
		smallButton(c, "clip-no", "✕", surfLow, mutedColor, true, a.DismissClipHint)
	})
}
