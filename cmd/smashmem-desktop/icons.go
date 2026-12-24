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

// SmashMem Open Book with Turning Pages vector mark — used for Sidebar Vault emblem and native Menu icons.
var smashBrandSVG = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">
  <path d="M3 9.5 C5.8 8.8 9.2 9.5 12 11.5 C14.8 9.5 18.2 8.8 21 9.5 V18 C18.2 17.2 14.8 17.9 12 19.8 C9.2 17.9 5.8 17.2 3 18 Z"/>
  <path d="M12 19.5 V11.2 C13.5 7.8 16.2 5.6 19.2 5.2 V9.2"/>
  <path d="M11.9 19 C10.2 15.6 8.0 13.2 5.4 11.8 C6.4 8.0 8.8 5.2 11.8 4.4 C12.4 7.4 12.2 12.2 11.9 19 Z" fill="currentColor" stroke="none"/>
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
