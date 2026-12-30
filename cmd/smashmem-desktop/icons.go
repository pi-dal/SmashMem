package main

import (
	_ "embed"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

//go:embed assets/dock_icon.png
var embeddedDockIconPNG []byte

//go:embed assets/tray_icon.png
var embeddedTrayIconPNG []byte

// SmashMem Open Book with Three Turning Pages (D / E / M0) vector mark — Sidebar Vault & native Menu icons.
var smashBrandSVG = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
  <path d="M3 17 C6.2 16.1 9.6 16.8 12 19 C14.4 16.8 17.8 16.1 21 17"/>
  <path d="M12.2 18 C13.9 14.3 16.7 11.4 20.1 10"/>
  <path d="M12.1 17.8 C13.0 13.0 15.0 8.6 17.8 6.1"/>
  <path d="M11.7 18 C9.9 14.4 7.5 11.8 4.4 10.4 C5.4 7.0 7.9 4.7 11.1 3.8 C11.9 6.8 11.9 11.5 11.7 18 Z" fill="currentColor" stroke="none"/>
</svg>`))

// Bespoke vector icons for the 4 coding-agent session connectors (Pi, Codex, Claude Code, Google Antigravity).
var iconPiAgent = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
  <path d="M5 7h14"/>
  <path d="M9 7v10.5c0 1.2-.5 2-1.5 2.5"/>
  <path d="M15 7v9.5a2 2 0 0 0 2 2h1"/>
</svg>`))

var iconCodexAgent = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
  <circle cx="12" cy="12" r="9"/>
  <path d="M12 3v9l7.8 4.5"/>
  <path d="M12 12 4.2 16.5"/>
  <circle cx="12" cy="12" r="3" fill="currentColor" fill-opacity="0.18"/>
</svg>`))

var iconClaudeAgent = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round">
  <path d="M12 3v18"/>
  <path d="M3 12h18"/>
  <path d="m5.6 5.6 12.8 12.8"/>
  <path d="m18.4 5.6-12.8 12.8"/>
</svg>`))

var iconAgyAgent = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round">
  <path d="M4.5 19.5 12 4.5l7.5 15"/>
  <path d="M8.5 14.5c2.2-1.2 4.8-1.2 7 0"/>
</svg>`))

var iconAtifAgent = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
  <circle cx="6" cy="6" r="2.5"/>
  <circle cx="18" cy="8" r="2.5"/>
  <circle cx="12" cy="18.5" r="2.5"/>
  <path d="M6 8.5v2a4 4 0 0 0 4 4h2v1.5"/>
  <path d="M18 10.5v.5a3.5 3.5 0 0 1-3.5 3.5H12"/>
</svg>`))

var iconMagpie = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
  <path d="M16 7h.01"/>
  <path d="M3.4 18H12a8 8 0 0 0 8-8V7a4 4 0 0 0-7.28-2.3L2 20"/>
  <path d="m20 7 2 .5-2 .5"/>
  <path d="M10 18v3"/>
  <path d="M14 17.75V21"/>
  <path d="M7 18a6 6 0 0 0 3.84-10.61"/>
</svg>`))

func connectorIcon(key string) *ui.SVG {
	switch key {
	case "pi":
		return iconPiAgent
	case "codex":
		return iconCodexAgent
	case "claude":
		return iconClaudeAgent
	case "agy":
		return iconAgyAgent
	case "atif":
		return iconAtifAgent
	default:
		return smashBrandSVG
	}
}

func trayTemplateIconPNG() []byte {
	return embeddedTrayIconPNG
}

func dockIconPNG() []byte {
	return embeddedDockIconPNG
}

func menuIcon(s *ui.SVG) *mygo.MenuIcon {
	ic, _ := mygo.NewMenuIconSVG(s, true)
	return ic
}
