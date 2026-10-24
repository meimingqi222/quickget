package ui

import (
	"github.com/egoist/mygo/ui"
	"github.com/meimingqi222/quickget/assets"
)

type View uint8

const (
	ViewAll View = iota
	ViewActive
	ViewDone
	ViewFailed
	ViewSettings
)

var AllViews = []View{ViewAll, ViewActive, ViewDone, ViewFailed, ViewSettings}

func (v View) Title(lang Language) string {
	switch v {
	case ViewAll:
		return TrViewAll(lang)
	case ViewActive:
		return TrViewActive(lang)
	case ViewDone:
		return TrViewDone(lang)
	case ViewFailed:
		return TrViewFailed(lang)
	case ViewSettings:
		return TrViewSettings(lang)
	default:
		return ""
	}
}

var appLogo = func() *ui.Bitmap {
	b, err := ui.DecodeBitmap(assets.IconPNG)
	if err != nil {
		panic(err)
	}
	return b
}()

func renderViewIcon(c *ui.Context, v View, fg ui.Color, size float32) {
	switch v {
	case ViewAll:
		ui.Column(c).Size(size, size).Shrink(0).Justify(ui.Center).Gap(3).Children(func() {
			ui.Box(c).Size(size, 2).Radius(999).Background(fg)
			ui.Box(c).Size(size*0.75, 2).Radius(999).Background(fg.Alpha(0.7))
			ui.Box(c).Size(size*0.9, 2).Radius(999).Background(fg)
		})
	case ViewActive:
		ui.Column(c).Size(size, size).Shrink(0).AlignItems(ui.Center).Justify(ui.Center).Gap(2).Children(func() {
			ui.Box(c).Size(2.5, size*0.38).Radius(999).Background(fg)
			ui.Box(c).Size(size*0.55, size*0.22).Radius(999).Background(fg)
		})
	case ViewDone:
		ui.Box(c).Size(size, size).Shrink(0).Radius(999).Border(2, fg).Center().Children(func() {
			ui.Text(c, "✓").FontSize(11).Bold().TextColor(fg)
		})
	case ViewFailed:
		ui.Box(c).Size(size, size).Shrink(0).Radius(999).Border(2, fg).Center().Children(func() {
			ui.Text(c, "!").FontSize(11).Bold().TextColor(fg)
		})
	case ViewSettings:
		ui.Box(c).Size(size, size).Shrink(0).Center().Children(func() {
			ui.Box(c).Size(size*0.72, size*0.72).Radius(999).Border(2, fg).Center().Children(func() {
				ui.Box(c).Size(size*0.28, size*0.28).Radius(999).Background(fg)
			})
		})
	}
}

func renderLinkIcon(c *ui.Context, fg ui.Color, size float32) {
	ui.Box(c).Size(size, size).Shrink(0).Center().Children(func() {
		ui.Box(c).Size(size*0.7, size*0.38).Radius(999).Border(2, fg)
	})
}

func renderCloseIcon(c *ui.Context, fg ui.Color, size float32) {
	ui.Box(c).Size(size, size).Shrink(0).Center().Children(func() {
		ui.Text(c, "✕").FontSize(12).Bold().TextColor(fg)
	})
}

func renderCheckbox(c *ui.Context, checked bool) {
	if checked {
		ui.Box(c).Size(16, 16).Shrink(0).Radius(4).Background(primaryColor).Center().Children(func() {
			ui.Text(c, "✓").FontSize(11).Bold().TextColor(onPrimary)
		})
		return
	}
	ui.Box(c).Size(16, 16).Shrink(0).Radius(4).Border(1, outlineVar).Background(cardColor)
}

func primaryButton(c *ui.Context, key, label string, enabled bool, action func()) {
	b := ui.ButtonBase(c.Key(key)).Padding(8, 20).Radius(999).Background(primaryColor).Disabled(!enabled || action == nil)
	if enabled && action != nil {
		b.Cursor(ui.CursorPointer)
		if b.Hovered() {
			b.Background(primaryBright)
		}
	}
	b.Children(func() {
		fg := onPrimary
		if !enabled {
			fg = onPrimary.Alpha(0.55)
		}
		ui.Text(c, label).FontSize(13).FontWeight(600).TextColor(fg)
	})
	if b.Clicked() && enabled && action != nil {
		action()
	}
}

func ghostButton(c *ui.Context, key, label string, enabled bool, action func()) {
	b := ui.ButtonBase(c.Key(key)).Padding(8, 16).Radius(999).Border(1, outlineVar).Disabled(!enabled || action == nil)
	fg := mutedColor
	if enabled && action != nil {
		b.Cursor(ui.CursorPointer)
		if b.Hovered() {
			b.Background(surfLow)
			fg = primaryColor
		}
	} else {
		fg = mutedColor.Alpha(0.45)
	}
	b.Children(func() {
		ui.Text(c, label).FontSize(13).TextColor(fg)
	})
	if b.Clicked() && enabled && action != nil {
		action()
	}
}

func smallButton(c *ui.Context, key, label string, bg, fg ui.Color, enabled bool, action func()) {
	b := ui.ButtonBase(c.Key(key)).Padding(4, 12).Radius(6).Background(bg).Border(1, outlineVar.Alpha(0.6)).Disabled(!enabled || action == nil)
	textCol := fg
	if enabled && action != nil {
		b.Cursor(ui.CursorPointer)
		if b.Hovered() {
			b.BorderColor(primaryColor.Alpha(0.8))
		}
	} else {
		textCol = fg.Alpha(0.4)
	}
	b.Children(func() {
		ui.Text(c, label).FontSize(12).FontWeight(600).TextColor(textCol)
	})
	if b.Clicked() && enabled && action != nil {
		action()
	}
}
