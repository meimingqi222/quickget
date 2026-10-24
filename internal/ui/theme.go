package ui

import "github.com/egoist/mygo/ui"

// ShellBackground 是主窗口背景色，来自 src/ui/theme.rs。
const ShellBackground = "#f9f9f9"

var (
	bgColor          = ui.Hex(ShellBackground)
	cardColor        = ui.Hex("#ffffff")
	surfLow          = ui.Hex("#f3f3f3")
	surfColor        = ui.Hex("#eeeeee")
	surfHigh         = ui.Hex("#e8e8e8")
	surfHighest      = ui.Hex("#e2e2e2")
	textColor        = ui.Hex("#1a1c1c")
	mutedColor       = ui.Hex("#404752")
	outlineColor     = ui.Hex("#717783")
	outlineVar       = ui.Hex("#c0c7d4")
	primaryColor     = ui.Hex("#005faa")
	primaryBright    = ui.Hex("#0078d4")
	primaryFixed     = ui.Hex("#d3e3ff")
	onPrimary        = ui.Hex("#ffffff")
	cautionColor     = ui.Hex("#974700")
	cautionContainer = ui.Hex("#ffdbc8")
	errorColor       = ui.Hex("#ba1a1a")
	errorContainer   = ui.Hex("#ffdad6")
	okColor          = ui.Hex("#1b6b3a")
	okContainer      = ui.Hex("#d4edda")
)

func theme() *ui.Theme {
	t := ui.LightTheme()
	t.Background, t.Text, t.TextMuted = bgColor, textColor, mutedColor
	t.Accent, t.AccentText, t.Focus = primaryColor, cardColor, primaryColor
	t.FontSize = 14
	return t
}
