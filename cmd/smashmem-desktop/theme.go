package main

import (
	"embed"
	"fmt"

	"github.com/AstraFoundry/design/packages/mygo/sunbeam"
	"github.com/egoist/mygo/ui"
)

// Fontsource Latin cuts. MyGo falls back to system faces for other scripts.
//
//go:embed assets/sunbeam/*.ttf
var fonts embed.FS

func init() {
	for _, face := range []struct{ file, family string }{
		{"fraunces-400", "Fraunces"}, {"ibm-plex-sans-400", "IBM Plex Sans"},
		{"ibm-plex-sans-500", "IBM Plex Sans"}, {"ibm-plex-sans-600", "IBM Plex Sans"},
		{"jetbrains-mono-400", "JetBrains Mono"},
	} {
		data, err := fonts.ReadFile("assets/sunbeam/" + face.file + ".ttf")
		if err == nil {
			err = ui.RegisterFont(data, face.family)
		}
		if err != nil {
			panic(fmt.Errorf("register %s: %w", face.file, err))
		}
	}
}

// Keep SMASH's evidence roles separate from Sunbeam's action colors.
type deskColors struct {
	Canvas, Sidebar, Card, CardHover, PillSelected              ui.Color
	GraphCanvas, GraphDot, GraphNodeBG, UserBubble, ToolSurface ui.Color
	Border, BorderStrong, Ink, Muted, Tertiary                  ui.Color
	LayerD, LayerE, LayerM0, LayerOV                            ui.Color
	Ok, Warn, Danger, Link, Scrim                               ui.Color
}

func desktopPalette(dark bool) deskColors {
	s := sunbeam.Light()
	if dark {
		s = sunbeam.Dark()
	}
	// Tint status ink toward the foreground for small text on either ground.
	return deskColors{
		Canvas: s.Background, Sidebar: s.Canvas, Card: s.Card, CardHover: s.Card.Mix(s.Foreground, .05),
		PillSelected: s.Secondary, GraphCanvas: s.Canvas, GraphDot: s.CanvasDot.Alpha(.65), GraphNodeBG: s.Card,
		UserBubble: s.Secondary, ToolSurface: s.Canvas, Border: s.Border, BorderStrong: s.Border.Mix(s.Foreground, .18),
		Ink: s.Foreground, Muted: s.MutedForeground, Tertiary: s.MutedForeground,
		LayerD: s.Foreground, LayerE: s.Info.Mix(s.Foreground, .45), LayerM0: s.MutedForeground, LayerOV: s.SecondaryForeground,
		Ok: s.Success.Mix(s.Foreground, .4), Warn: s.Danger.Mix(s.MutedForeground, .45).Mix(s.Foreground, .32), Danger: s.Danger.Mix(s.Foreground, .35),
		Link: s.Info.Mix(s.Foreground, .38), Scrim: s.Scrim,
	}
}

func smashTheme(c *ui.Context) *ui.Theme {
	t := sunbeam.Theme(c.Theme().Dark)
	// Ochre keeps dark ink in both appearances. Derive each state from
	// the resting face so press and hover cannot double-darken it.
	t.Accent = ui.Hex("#B48A4A")
	t.Focus = ui.Hex("#936D36")
	if t.Dark {
		t.Accent = ui.Hex("#C49A58")
		t.Focus = t.Accent
	}
	t.AccentText = sunbeam.Ink900
	t.AccentHover = t.Accent.Mix(sunbeam.Ink50, .13)
	t.AccentPressed = t.Accent.Mix(t.AccentText, .09)
	t.Font = sunbeam.TypeBodyMD.Families[0]
	t.FontSize = sunbeam.TypeBodySM.Size
	t.Selection = t.Text.Alpha(.18)
	t.Scrollbar = t.TextMuted.Alpha(.42)
	return t
}

func pageTitle(c *ui.Context, p deskColors, title string) ui.Element {
	return ui.Text(c, title).Font(sunbeam.TypeHeadlineLG.Families[0]).FontSize(40).LetterSpacing(-.8).FontWeight(400).TextColor(p.Ink)
}

func sectionTitle(c *ui.Context, p deskColors, title string) ui.Element {
	return ui.Text(c, title).FontSize(21).LetterSpacing(-.2).FontWeight(500).TextColor(p.Ink)
}

func primaryButton(c *ui.Context, _ deskColors, text string, fn func()) ui.Element {
	e := ui.ButtonBase(c).Height(34).Padding(0, 14).Radius(17).Center().Shrink(0).Cursor(ui.CursorPointer).OnClick(fn)
	t := c.Theme()
	bg := t.Accent
	switch {
	case e.Pressed():
		bg = t.AccentPressed
	case e.Hovered():
		bg = t.AccentHover
	}
	if sunbeam.Current() == sunbeam.Raised {
		s := sunbeam.Colors(c)
		e.Border(1, s.RaisedPrimaryEdge).InsetShadow(0, 1, 0, 0, s.RaisedPrimaryHighlight)
	}
	return e.Background(bg).TextColor(t.AccentText).Children(func() {
		ui.Text(c, text).FontSize(sunbeam.TypeLabelMD.Size).FontWeight(500).SingleLine()
	})
}

func quietButton(c *ui.Context, p deskColors, icon *ui.SVG, text string, fn func()) ui.Element {
	if icon == nil {
		return sunbeam.Button(c, text).Height(32).Padding(0, 12).Shrink(0).OnClick(fn)
	}
	e := ui.ButtonBase(c).Height(32).Radius(16).Padding(0, 12, 0, 8).Gap(6).Center().Shrink(0).Cursor(ui.CursorPointer).OnClick(fn)
	return sunbeam.Face(c, e).Children(func() {
		ui.Icon(c, icon).Size(14, 14).TextColor(p.Ink)
		ui.Text(c, text).FontSize(13).FontWeight(500).SingleLine().TextColor(p.Ink)
	})
}

func pillTab(c *ui.Context, p deskColors, label string, active bool, fn func()) {
	e := ui.ButtonBase(c.Key("tab-"+label)).Height(32).Padding(0, 11).Radius(16).Center().Shrink(0).Cursor(ui.CursorPointer).OnClick(fn)
	ink := p.Muted
	if active {
		e.Background(p.Ink)
		ink = p.Canvas
	} else if e.Hovered() || e.FocusVisible() {
		e.Background(p.PillSelected)
		ink = p.Ink
	}
	e.Children(func() { ui.Text(c, label).FontSize(13).FontWeight(500).TextColor(ink).SingleLine() })
}

func softTag(c *ui.Context, p deskColors, kind, text string) {
	if text == "" {
		return
	}
	var status ui.Color
	switch kind {
	case "ok":
		status = p.Ok
	case "warn":
		status = p.Warn
	case "danger":
		status = p.Danger
	default:
		sunbeam.Badge(c, text).Shrink(0)
		return
	}
	ui.Row(c).Height(20).AlignItems(ui.Center).Gap(5).Padding(0, 6).Shrink(0).Children(func() {
		ui.Box(c).Size(6, 6).Radius(3).Background(status)
		ui.Text(c, text).FontSize(12).FontWeight(500).TextColor(status)
	})
}

func surface(c *ui.Context, p deskColors) ui.Element {
	return ui.Column(c).FillWidth().Padding(18, 20).Gap(10).Radius(sunbeam.RadiusXL).Background(p.Card).Border(1, p.Border)
}

// Floating surfaces and their controls use raised material together.
func floatingPanel(c *ui.Context, e ui.Element, build func()) {
	sunbeam.PanelSurface(c, e).Children(func() { sunbeam.Layer(sunbeam.Raised, build) })
}
