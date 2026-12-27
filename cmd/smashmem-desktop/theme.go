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
	Canvas, Sidebar, Card, CardHover, Well, Selected            ui.Color
	Artwork                                                     *ui.Bitmap
	ArtVeil, Focus                                              ui.Color
	GraphCanvas, GraphDot, GraphNodeBG, UserBubble, ToolSurface ui.Color
	Border, BorderStrong, Ink, Muted, Tertiary                  ui.Color
	LayerD, LayerE, LayerM0, LayerOV                            ui.Color
	Ok, Warn, Danger, Link, Scrim                               ui.Color
}

// All reading surfaces, including the shell, graph and the Home artwork,
// share the same paper or graphite ground. Never use text as a fill.
func desktopPalette(dark bool) deskColors {
	s := sunbeam.Light()
	canvas, rail, card := ui.Hex("#F7F6F2"), ui.Hex("#F1F0EB"), ui.Hex("#FCFBF8")
	ink, muted := ui.Hex("#292824"), ui.Hex("#66645D")
	artwork, veil := ocean, canvas.Alpha(.59)
	if dark {
		s = sunbeam.Dark()
		canvas, rail, card = ui.Hex("#1C1C1A"), ui.Hex("#191917"), ui.Hex("#262624")
		ink, muted = ui.Hex("#F2F1EB"), ui.Hex("#BBBAB2")
		artwork, veil = forest, canvas.Alpha(.4)
	}
	border := canvas.Mix(ink, .12)
	well := canvas.Mix(ink, .065)
	return deskColors{
		Canvas: canvas, Sidebar: rail, Card: card, CardHover: card.Mix(ink, .045),
		Well: well, Selected: canvas.Mix(ink, .105).Mix(s.Primary, .045),
		Artwork: artwork, ArtVeil: veil, Focus: canvas.Mix(ink, .62),
		GraphCanvas: canvas, GraphDot: canvas.Mix(ink, .16), GraphNodeBG: card,
		UserBubble: well, ToolSurface: rail, Border: border, BorderStrong: canvas.Mix(ink, .24),
		Ink: ink, Muted: muted, Tertiary: muted,
		LayerD: ink, LayerE: s.Info.Mix(ink, .45), LayerM0: muted, LayerOV: ink,
		Ok: s.Success.Mix(ink, .4), Warn: s.Danger.Mix(muted, .45).Mix(ink, .32), Danger: s.Danger.Mix(ink, .35),
		Link: s.Info.Mix(ink, .38), Scrim: s.Scrim,
	}
}

func smashTheme(c *ui.Context) *ui.Theme {
	t := sunbeam.Theme(c.Theme().Dark)
	p := desktopPalette(t.Dark)
	t.Background, t.Surface, t.Border = p.Canvas, p.Card, p.Border
	t.SurfaceHover, t.SurfacePressed = p.CardHover, p.Selected
	t.Text, t.TextMuted, t.Focus = p.Ink, p.Muted, p.Focus
	t.Success, t.Warning, t.Danger = p.Ok, p.Warn, p.Danger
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
	return sunbeam.PrimaryButton(c, text).Height(34).Padding(0, 14).Shrink(0).OnClick(fn)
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
		e.Background(p.Selected)
		ink = p.Ink
	} else if e.Hovered() || e.FocusVisible() {
		e.Background(p.Well)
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
		sunbeam.Badge(c, text).Background(p.Well).TextColor(p.Ink).Shrink(0)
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
	p := desktopPalette(c.Theme().Dark)
	sunbeam.PanelSurface(c, e).Gradient(p.Card, p.Canvas, 180).Border(1, p.Border).TextColor(p.Ink).
		Children(func() { sunbeam.Layer(sunbeam.Raised, build) })
}
