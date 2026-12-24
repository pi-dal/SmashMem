package main

import (
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/theme"
)

// ledgerColors implements the chosen Direction A: Precision Ledger (Radix Slate + Indigo + Layer Tri-Color).
type ledgerColors struct {
	Canvas, Sidebar, Surface, Fill, Hover, Selected ui.Color
	Border, ControlBorder                           ui.Color
	Ink, Muted, Accent, AccentText, AccentInk       ui.Color
	LayerD, LayerDBG                                ui.Color
	LayerE, LayerEBG                                ui.Color
	LayerM0, LayerM0BG                              ui.Color
	LayerOV, LayerOVBG                              ui.Color
	Ok, OkBG, Warn, WarnBG, Danger, DangerBG        ui.Color
}

func ledgerPalette(dark bool) ledgerColors {
	if dark {
		return ledgerColors{
			Canvas: ui.Hex("#111113"), Sidebar: ui.Hex("#16171a"), Surface: ui.Hex("#1b1c20"),
			Fill: ui.Hex("#212225"), Hover: ui.Hex("#272a2d"), Selected: ui.Hex("#182449"),
			Border: ui.Hex("#31343a"), ControlBorder: ui.Hex("#43484e"),
			Ink: ui.Hex("#edeef0"), Muted: ui.Hex("#b0b4ba"),
			Accent: ui.Hex("#5b7fff"), AccentText: ui.Hex("#9eb1ff"), AccentInk: ui.Hex("#0f1424"),
			LayerD: ui.Hex("#9eb1ff"), LayerDBG: ui.Hex("#182449"),
			LayerE: ui.Hex("#5cd0e5"), LayerEBG: ui.Hex("#122b33"),
			LayerM0: ui.Hex("#b2b8c0"), LayerM0BG: ui.Hex("#23262b"),
			LayerOV: ui.Hex("#c4b5fd"), LayerOVBG: ui.Hex("#241b3d"),
			Ok: ui.Hex("#46d994"), OkBG: ui.Hex("#122b20"),
			Warn: ui.Hex("#ffd13b"), WarnBG: ui.Hex("#2e240b"),
			Danger: ui.Hex("#ff9996"), DangerBG: ui.Hex("#36191b"),
		}
	}
	return ledgerColors{
		Canvas: ui.Hex("#fcfcfd"), Sidebar: ui.Hex("#f4f5f7"), Surface: ui.Hex("#ffffff"),
		Fill: ui.Hex("#f0f0f3"), Hover: ui.Hex("#e8e8ec"), Selected: ui.Hex("#edf2fe"),
		Border: ui.Hex("#d9d9e0"), ControlBorder: ui.Hex("#cdced6"),
		Ink: ui.Hex("#1c2024"), Muted: ui.Hex("#5a5e66"),
		Accent: ui.Hex("#3e63dd"), AccentText: ui.Hex("#3451b2"), AccentInk: ui.Hex("#ffffff"),
		LayerD: ui.Hex("#3451b2"), LayerDBG: ui.Hex("#edf2fe"),
		LayerE: ui.Hex("#0c6c86"), LayerEBG: ui.Hex("#e6f6f9"),
		LayerM0: ui.Hex("#4c535b"), LayerM0BG: ui.Hex("#f0f0f3"),
		LayerOV: ui.Hex("#5b3fd6"), LayerOVBG: ui.Hex("#f1edff"),
		Ok: ui.Hex("#1d764e"), OkBG: ui.Hex("#e6f6ed"),
		Warn: ui.Hex("#945700"), WarnBG: ui.Hex("#fff4d6"),
		Danger: ui.Hex("#c6282e"), DangerBG: ui.Hex("#ffecec"),
	}
}

func smashTheme(c *ui.Context) *ui.Theme {
	p := ledgerPalette(c.Theme().Dark)
	t := theme.Palette(c.Theme().Dark)
	t.Background = p.Canvas
	t.Surface = p.Surface
	t.SurfaceHover = p.Hover
	t.SurfacePressed = p.Selected
	t.Text = p.Ink
	t.TextMuted = p.Muted
	t.Border = p.Border
	t.Accent = p.Accent
	t.AccentText = p.AccentInk
	t.AccentHover = p.Accent.Mix(p.Ink, .12)
	t.AccentPressed = p.Accent.Mix(p.Ink, .20)
	t.Success = p.Ok
	t.Warning = p.Warn
	t.Danger = p.Danger
	t.Focus = p.Accent.Alpha(.8)
	t.Selection = p.Accent.Alpha(.22)
	t.Scrollbar = p.Muted.Alpha(.45)
	t.Radius = 6
	t.FontSize = 13
	return t
}

func primaryBtn(c *ui.Context, text string) ui.Element {
	return components.Button(c, text, components.ButtonPrimary).FontSize(12)
}

func outlineBtn(c *ui.Context, text string) ui.Element {
	return components.Button(c, text, components.ButtonOutline).FontSize(12)
}

func ghostBtn(c *ui.Context, text string) ui.Element {
	return components.Button(c, text, components.ButtonGhost).FontSize(12)
}

func layerPill(c *ui.Context, p ledgerColors, layer, text string) {
	fg, bg := p.LayerM0, p.LayerM0BG
	switch layer {
	case "D":
		fg, bg = p.LayerD, p.LayerDBG
	case "E":
		fg, bg = p.LayerE, p.LayerEBG
	case "OVERLAY":
		fg, bg = p.LayerOV, p.LayerOVBG
	case "OK":
		fg, bg = p.Ok, p.OkBG
	case "WARN":
		fg, bg = p.Warn, p.WarnBG
	case "DANGER":
		fg, bg = p.Danger, p.DangerBG
	}
	ui.Row(c).Padding(2, 7).Radius(4).Background(bg).Shrink(0).Children(func() {
		ui.Text(c, text).FontSize(12).FontWeight(600).TextColor(fg)
	})
}

func cardBox(c *ui.Context, p ledgerColors) ui.Element {
	return ui.Column(c).FillWidth().Padding(12, 14).Gap(8).Radius(8).
		Background(p.Surface).Border(0.5, p.Border)
}
