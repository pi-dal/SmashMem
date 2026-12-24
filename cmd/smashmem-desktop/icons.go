package main

import (
	"bytes"
	"image/color"
	"image/png"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
)

// SmashMem bespoke Three-Layer monogram (D / E / M0 stacked rounded diamonds) — used for Tray, Dock, and Vault mark.
var smashBrandSVG = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.9" stroke-linecap="round" stroke-linejoin="round">
  <polygon points="12 3 21 7.8 12 12.6 3 7.8 12 3"/>
  <polyline points="3 12.4 12 17.2 21 12.4"/>
  <polyline points="3 16.8 12 21.4 21 16.8"/>
</svg>`))

// Dedicated macOS Dock app icon: obsidian rounded squircle with luminous 3-layer SMASH emblem.
var smashDockSVG = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" width="256" height="256" viewBox="0 0 256 256">
  <rect x="16" y="16" width="224" height="224" rx="54" fill="#18191D" stroke="#2F333D" stroke-width="4"/>
  <g fill="none" stroke-linecap="round" stroke-linejoin="round">
    <polygon points="128,58 198,94 128,130 58,94" fill="#93A8F8" fill-opacity="0.22" stroke="#93A8F8" stroke-width="10"/>
    <polyline points="58,130 128,166 198,130" stroke="#5BC0CE" stroke-width="10"/>
    <polyline points="58,164 128,200 198,164" stroke="#E5E7EB" stroke-width="10"/>
  </g>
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
	// 36x36 Retina template PNG (black + transparent alpha) so macOS tints it natively in light & dark menu bars.
	img := smashBrandSVG.Image(36, 36, color.Black)
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func dockIconPNG() []byte {
	img := smashDockSVG.Image(256, 256, color.White)
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func menuIcon(s *ui.SVG) *mygo.MenuIcon {
	ic, _ := mygo.NewMenuIconSVG(s, true)
	return ic
}
