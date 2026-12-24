package main

import (
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/theme"
)

// nmemColors mirrors local Nowledge Mem's exact monochrome editorial palette
// (extracted directly from Nowledge Mem's :root / .dark CSS tokens + live app screenshot).
type nmemColors struct {
	// Surfaces
	Canvas       ui.Color // Main page background (#202020 dark / #FFFFFF light)
	Sidebar      ui.Color // Left navigation rail (#1C1C1C dark / #F9F9F9 light)
	SubSidebar   ui.Color // Settings secondary rail (#202020 dark / #FAFAFA light)
	Card         ui.Color // Elevated card / container (#252525 dark / #FFFFFF light)
	CardHover    ui.Color // Subtle row hover (#2D2D2D dark / #F5F5F5 light)
	PillSelected ui.Color // Selected nav / active tab pill (#323232 dark / #EFEFEF light)
	Popover      ui.Color // Floating popover / modal (#232323 dark / #FFFFFF light)
	GraphCanvas  ui.Color // Exact KnowledgeGraphNew stage (#121416 dark / #FBFCFB light)
	GraphNodeBG  ui.Color // Node card fill on graph stage
	UserBubble   ui.Color // Exact Nowledge Mem --message-user tinted bubble
	ToolSurface  ui.Color // Subtle monospaced tool execution strip

	// Borders
	Border       ui.Color // Whisper hairline (rgba white 0.08 / black 0.08)
	BorderStrong ui.Color // Control / input border (rgba white 0.13 / black 0.13)

	// Ink
	Ink         ui.Color // Primary foreground (#F5F6F7 dark / #111827 light)
	Muted       ui.Color // Secondary copy (#9E9E9E dark / #63666D light)
	Tertiary    ui.Color // Section headers, keycaps (#6B6B6B dark / #8A8D93 light)

	// Monochrome Primary Action (pure white in dark, pure black in light)
	ActionPrimaryBG ui.Color
	ActionPrimaryFG ui.Color
	ActionQuietBG   ui.Color
	ActionQuietFG   ui.Color

	// Exact Nowledge Mem Muted Pastel Tags
	TagSourceBG, TagSourceFG ui.Color // Teal-slate (pi, codex, claude, agy)
	TagTypeBG, TagTypeFG     ui.Color // Lavender-slate (decision, fact, D)
	TagLabelBG, TagLabelFG   ui.Color // Warm-sand (labels, overlays)

	// Subtle Three-Layer Graph Accents & Status
	LayerD  ui.Color
	LayerE  ui.Color
	LayerM0 ui.Color
	LayerOV ui.Color
	Ok      ui.Color
	Warn    ui.Color
	Danger  ui.Color
	LinkBlue ui.Color
}

func nmemPalette(dark bool) nmemColors {
	if dark {
		return nmemColors{
			Canvas:       ui.Hex("#1E1E1E"),
			Sidebar:      ui.Hex("#1B1B1B"),
			SubSidebar:   ui.Hex("#1E1E1E"),
			Card:         ui.Hex("#242424"),
			CardHover:    ui.Hex("#2C2C2C"),
			PillSelected: ui.Hex("#323232"),
			Popover:      ui.Hex("#232323"),
			GraphCanvas:  ui.Hex("#121416"),
			GraphNodeBG:  ui.Hex("#1B1E22"),
			UserBubble:   ui.Hex("#282C30"),
			ToolSurface:  ui.Hex("#1A1C1F"),

			Border:       ui.RGBA(255, 255, 255, 0.08),
			BorderStrong: ui.RGBA(255, 255, 255, 0.14),

			Ink:      ui.Hex("#F3F4F6"),
			Muted:    ui.Hex("#A1A1AA"),
			Tertiary: ui.Hex("#71717A"),

			ActionPrimaryBG: ui.Hex("#F3F4F6"),
			ActionPrimaryFG: ui.Hex("#111111"),
			ActionQuietBG:   ui.Hex("#2A2A2A"),
			ActionQuietFG:   ui.Hex("#E4E4E7"),

			TagSourceBG: ui.Hex("#24363E"), TagSourceFG: ui.Hex("#B2D3E0"),
			TagTypeBG:   ui.Hex("#322C3E"), TagTypeFG:   ui.Hex("#CBC4E2"),
			TagLabelBG:  ui.Hex("#3A3125"), TagLabelFG:  ui.Hex("#DCCFB9"),

			LayerD:   ui.Hex("#93A8F8"),
			LayerE:   ui.Hex("#5BC0CE"),
			LayerM0:  ui.Hex("#9CA3AF"),
			LayerOV:  ui.Hex("#BFA8F6"),
			Ok:       ui.Hex("#2BB6A3"),
			Warn:     ui.Hex("#E59938"),
			Danger:   ui.Hex("#F07F7F"),
			LinkBlue: ui.Hex("#4B9CF5"),
		}
	}
	return nmemColors{
		Canvas:       ui.Hex("#FFFFFF"),
		Sidebar:      ui.Hex("#F8F8F8"),
		SubSidebar:   ui.Hex("#FAFAFA"),
		Card:         ui.Hex("#FFFFFF"),
		CardHover:    ui.Hex("#F4F4F5"),
		PillSelected: ui.Hex("#ECECEE"),
		Popover:      ui.Hex("#FFFFFF"),
		GraphCanvas:  ui.Hex("#FBFCFB"),
		GraphNodeBG:  ui.Hex("#FFFFFF"),
		UserBubble:   ui.Hex("#F0F6F7"),
		ToolSurface:  ui.Hex("#F7F7F9"),

		Border:       ui.RGBA(0, 0, 0, 0.08),
		BorderStrong: ui.RGBA(0, 0, 0, 0.14),

		Ink:      ui.Hex("#111827"),
		Muted:    ui.Hex("#63666D"),
		Tertiary: ui.Hex("#8E9299"),

		ActionPrimaryBG: ui.Hex("#141414"),
		ActionPrimaryFG: ui.Hex("#FFFFFF"),
		ActionQuietBG:   ui.Hex("#F4F4F5"),
		ActionQuietFG:   ui.Hex("#27272A"),

		TagSourceBG: ui.Hex("#ECF4F6"), TagSourceFG: ui.Hex("#3E5D6B"),
		TagTypeBG:   ui.Hex("#F1EFF7"), TagTypeFG:   ui.Hex("#64677A"),
		TagLabelBG:  ui.Hex("#F5F1EA"), TagLabelFG:  ui.Hex("#74685B"),

		LayerD:   ui.Hex("#4A63C8"),
		LayerE:   ui.Hex("#1B7D8C"),
		LayerM0:  ui.Hex("#5A6068"),
		LayerOV:  ui.Hex("#7356C8"),
		Ok:       ui.Hex("#12A594"),
		Warn:     ui.Hex("#C76A00"),
		Danger:   ui.Hex("#DC3545"),
		LinkBlue: ui.Hex("#2563EB"),
	}
}

func smashTheme(c *ui.Context) *ui.Theme {
	p := nmemPalette(c.Theme().Dark)
	t := theme.Palette(c.Theme().Dark)
	t.Background = p.Canvas
	t.Surface = p.Card
	t.SurfaceHover = p.CardHover
	t.SurfacePressed = p.PillSelected
	t.Text = p.Ink
	t.TextMuted = p.Muted
	t.Border = p.BorderStrong
	t.Accent = p.ActionPrimaryBG
	t.AccentText = p.ActionPrimaryFG
	t.AccentHover = p.ActionPrimaryBG.Alpha(0.86)
	t.AccentPressed = p.ActionPrimaryBG.Alpha(0.76)
	t.Success = p.Ok
	t.Warning = p.Warn
	t.Danger = p.Danger
	t.Focus = p.BorderStrong
	t.Selection = p.PillSelected
	t.Scrollbar = p.Tertiary.Alpha(0.45)
	t.Radius = 8
	t.FontSize = 13
	return t
}

// Editorial Serif Display Page Title (1:1 Nowledge Mem "Connectors", "Memories", "Home")
func serifPageTitle(c *ui.Context, p nmemColors, title string) ui.Element {
	return ui.Text(c, title).Font("Georgia").FontSize(30).FontWeight(400).TextColor(p.Ink)
}

func serifSectionTitle(c *ui.Context, p nmemColors, title string) ui.Element {
	return ui.Text(c, title).Font("Georgia").FontSize(20).FontWeight(400).TextColor(p.Ink)
}

// Monochrome primary action button (pure white on dark, pure black on light).
func primaryPillBtn(c *ui.Context, p nmemColors, text string, fn func()) ui.Element {
	return components.Button(c, text, components.ButtonGhost).FontSize(13).FontWeight(500).
		Background(p.ActionPrimaryBG).TextColor(p.ActionPrimaryFG).
		Padding(7, 14).Radius(8).OnClick(fn)
}

// Quiet secondary button with subtle hairline border (matches "Copy update", "Browse sessions", "Pause" in Nowledge Mem).
func quietPillBtn(c *ui.Context, p nmemColors, icon *ui.SVG, text string, fn func()) ui.Element {
	return ui.Row(c).AlignItems(ui.Center).Gap(6).Padding(6, 11).Radius(8).Shrink(0).
		Background(p.ActionQuietBG).Border(0.5, p.BorderStrong).Cursor(ui.CursorPointer).
		OnClick(fn).Children(func() {
		if icon != nil {
			components.Icon(c, icon).Size(13, 13).TextColor(p.ActionQuietFG)
		}
		ui.Text(c, text).FontSize(12.5).FontWeight(500).TextColor(p.ActionQuietFG).SingleLine()
	})
}

// Borderless segmented pill tab (matches "AI Tools | MCP | Browser Extension" in Nowledge Mem).
func pillTab(c *ui.Context, p nmemColors, label string, active bool, fn func()) {
	bg := ui.RGBA(0, 0, 0, 0)
	fg := p.Muted
	weight := 400
	if active {
		bg = p.PillSelected
		fg = p.Ink
		weight = 500
	}
	ui.Row(c.Key("tab-"+label)).Padding(5, 12).Radius(999).Background(bg).Shrink(0).
		Cursor(ui.CursorPointer).OnClick(fn).Children(func() {
		ui.Text(c, label).FontSize(12.5).FontWeight(weight).TextColor(fg).SingleLine()
	})
}

// Muted pastel pill tag matching Nowledge Mem's exact tag roles ("source", "type", "label", "neutral", "ok", "warn", "danger").
func softTag(c *ui.Context, p nmemColors, kind, text string) {
	if text == "" {
		return
	}
	bg, fg := p.PillSelected, p.Muted
	switch kind {
	case "source", "E":
		bg, fg = p.TagSourceBG, p.TagSourceFG
	case "type", "D":
		bg, fg = p.TagTypeBG, p.TagTypeFG
	case "label", "OVERLAY":
		bg, fg = p.TagLabelBG, p.TagLabelFG
	case "ok":
		bg, fg = p.Ok.Alpha(0.16), p.Ok
	case "warn":
		bg, fg = p.Warn.Alpha(0.18), p.Warn
	case "danger":
		bg, fg = p.Danger.Alpha(0.18), p.Danger
	}
	ui.Row(c).Padding(2, 8).Radius(6).Background(bg).Shrink(0).Children(func() {
		ui.Text(c, text).FontSize(11.5).FontWeight(500).TextColor(fg)
	})
}

// Clean Nowledge Mem 12px rounded container card with whisper hairline border.
func nmemCard(c *ui.Context, p nmemColors) ui.Element {
	return ui.Column(c).FillWidth().Padding(16, 18).Gap(10).Radius(12).
		Background(p.Card).Border(0.5, p.Border)
}
