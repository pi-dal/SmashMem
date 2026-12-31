package main

import (
	"fmt"

	"github.com/AstraFoundry/design/packages/mygo/sunbeam"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/components"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/oneo-me/onevra/source/shells/sidebar"
)

type stagePipelineStep struct {
	title, detail string
	doneAt        int
	activeAt      int
}

func (a *application) showBootScreen() bool {
	return a.booting || a.bootError != ""
}

func (a *application) showShutdownScreen() bool {
	return a.closing
}

func (a *application) showStageScreen() bool {
	return a.showShutdownScreen() || a.showBootScreen()
}

func (a *application) syncBootPage() {
	if a.onBootChange != nil {
		a.onBootChange(a.showStageScreen())
	}
}

func (a *application) finishBoot() {
	if !a.booting && a.bootError == "" {
		return
	}
	a.bootStep = 4
	a.booting = false
	a.bootError = ""
	a.noticeMsg = ""
	a.syncBootPage()
}

func (a *application) dismissBootScreen() {
	a.booting = false
	a.bootError = ""
	a.syncBootPage()
}

func (a *application) bootProgress() float64 {
	switch a.bootStep {
	case 0:
		return 0.18
	case 1:
		return 0.45
	case 2:
		return 0.72
	case 3:
		return 0.90
	default:
		return 1.0
	}
}

func (a *application) shutdownProgress() float64 {
	switch a.closingStep {
	case 0:
		return 0.24
	case 1:
		return 0.56
	case 2:
		return 0.84
	default:
		return 1.0
	}
}

func (a *application) viewStageScreen(c *ui.Context, p deskColors) {
	if a.showShutdownScreen() {
		a.viewShutdownScreen(c, p)
		return
	}
	a.viewBootScreen(c, p)
}

func (a *application) renderStageFrame(c *ui.Context, p deskColors, subtitle string, body func()) {
	topInset := float32(0)
	if a.inShell {
		topInset = sidebar.HeaderHeight(c)
	}
	ui.Column(c).Fill().Padding(topInset+24, 32, 32, 32).Center().Background(p.Canvas).Children(func() {
		// Sunbeam Stage Card: 40px outer radius, 20px inset, 20px concentric solid focus panel.
		ui.Box(c).Width(520).Radius(40).Clip().Background(p.Sidebar).Border(1, p.Border).Children(func() {
			if p.Artwork != nil {
				ui.Image(c, p.Artwork).Absolute().Top(0).Left(0).Right(0).Bottom(0).Fit(ui.Cover).PassThrough()
			}
			ui.Column(c).FillWidth().Padding(20).Background(p.ArtVeil).ZIndex(1).Children(func() {
				ui.Column(c).FillWidth().Padding(28, 30).Gap(20).Radius(20).Background(p.Card).Border(1, p.Border).Children(func() {
					// Group 1: Brand identity
					ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(12).Children(func() {
						ui.Row(c).Size(40, 40).Radius(10).Background(p.Selected).Center().Shrink(0).Children(func() {
							components.Icon(c, smashBrandSVG).Size(24, 24).TextColor(p.Ink)
						})
						ui.Column(c).MinWidth(0).Grow(1).Gap(2).Children(func() {
							ui.Text(c, "SmashMem").Font(sunbeam.TypeHeadlineLG.Families[0]).FontSize(26).FontWeight(400).LetterSpacing(-0.5).TextColor(p.Ink)
							ui.Text(c, subtitle).FontSize(13).TextColor(p.Muted)
						})
					})

					body()
				})
			})
		})

		addr := a.cfg.APIAddr
		if addr == "" {
			addr = a.apiURL
		}
		ui.Text(c, fmt.Sprintf("v%s  ·  %s", version, addr)).Font("JetBrains Mono").FontSize(12).TextColor(p.Muted).Margin(16, 0, 0, 0)
	})
}

func renderStagePipeline(c *ui.Context, p deskColors, keyPrefix string, currentStep int, steps []stagePipelineStep) {
	ui.Column(c).FillWidth().Gap(8).Padding(12, 14).Radius(12).Background(p.Well).Children(func() {
		for i, st := range steps {
			done := currentStep >= st.doneAt
			active := !done && currentStep >= st.activeAt
			dotCol := p.BorderStrong
			titleCol := p.Muted
			weight := 400
			if done {
				dotCol = p.Ok
				titleCol = p.Ink
			} else if active {
				dotCol = p.Ink
				titleCol = p.Ink
				weight = 500
			}
			ui.Row(c.Key(fmt.Sprintf("%s-%d", keyPrefix, i))).FillWidth().AlignItems(ui.Center).Gap(10).Children(func() {
				ui.Box(c).Size(7, 7).Radius(4).Background(dotCol).Shrink(0)
				ui.Text(c, st.title).FontSize(13).FontWeight(weight).TextColor(titleCol).Shrink(0)
				ui.Spacer(c)
				ui.Text(c, st.detail).FontSize(12).TextColor(p.Muted).SingleLine().Ellipsis("…")
			})
		}
	})
}

// viewBootScreen renders a full-window Sunbeam startup stage while the local
// PostgreSQL 16 + SMASH kernel starts and loads the initial workspace snapshot.
func (a *application) viewBootScreen(c *ui.Context, p deskColors) {
	a.renderStageFrame(c, p, "Local memory & provenance workbench", func() {
		if a.bootError != "" {
			// Failure state: concise error well + one yellow primary Retry action.
			ui.Column(c).FillWidth().Gap(14).Children(func() {
				ui.Column(c).FillWidth().Padding(14, 16).Gap(6).Radius(12).Background(p.Well).Children(func() {
					ui.Row(c).AlignItems(ui.Center).Gap(8).Children(func() {
						components.Icon(c, lucide.ShieldAlert()).Size(15, 15).TextColor(p.Danger)
						ui.Text(c, "Engine failed to start").FontSize(14).FontWeight(500).TextColor(p.Danger)
					})
					ui.Text(c, a.bootError).Font("JetBrains Mono").FontSize(12).LineHeight(1.45).TextColor(p.Muted).Selectable()
				})
				ui.Row(c).Wrap().Gap(8).Children(func() {
					primaryButton(c, p, "Retry", func() { a.bootOrAttach(a.cfg) })
					quietButton(c, p, nil, "Continue offline", a.dismissBootScreen)
				})
			})
			return
		}

		stage := a.bootStage
		if stage == "" {
			stage = "Starting local engine…"
		}
		ui.Column(c).FillWidth().Gap(12).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sunbeam.Spinner(c).Label(stage)
				ui.Text(c, stage).FontSize(14).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
			})
			sunbeam.Progress(c, a.bootProgress()).Label("Engine startup progress")
		})

		renderStagePipeline(c, p, "boot-step", a.bootStep, []stagePipelineStep{
			{"Local engine", "Managed PostgreSQL 16 & HTTP/MCP server", 2, 0},
			{"Provenance store", "Verifying M0 / E / D status", 3, 2},
			{"Workspace snapshot", "Working memory, memories & threads", 4, 3},
		})
	})
}

// viewShutdownScreen renders the matching Sunbeam exit stage while the local
// HTTP/MCP server, session watchers, and PostgreSQL 16 cluster flush and stop.
func (a *application) viewShutdownScreen(c *ui.Context, p deskColors) {
	a.renderStageFrame(c, p, "Closing workspace & local engine", func() {
		stage := a.closingStage
		if stage == "" {
			stage = "Stopping local engine…"
		}
		ui.Column(c).FillWidth().Gap(12).Children(func() {
			ui.Row(c).FillWidth().AlignItems(ui.Center).Gap(8).Children(func() {
				sunbeam.Spinner(c).Label(stage)
				ui.Text(c, stage).FontSize(14).FontWeight(500).TextColor(p.Ink).SingleLine().Ellipsis("…").MinWidth(0).Grow(1)
			})
			sunbeam.Progress(c, a.shutdownProgress()).Label("Engine shutdown progress")
		})

		renderStagePipeline(c, p, "shutdown-step", a.closingStep, []stagePipelineStep{
			{"API & sync workers", "Draining HTTP/MCP & background jobs", 1, 0},
			{"Session watchers", "Releasing agent transcript watchers", 2, 1},
			{"PostgreSQL 16 store", "Flushing WAL & closing local cluster", 3, 2},
		})

		if a.closingSlow && a.forceExitFn != nil {
			ui.Row(c).FillWidth().Wrap().AlignItems(ui.Center).Justify(ui.SpaceBetween).Gap(10).Children(func() {
				ui.Text(c, "Taking longer than usual to flush local data.").FontSize(12.5).TextColor(p.Muted)
				quietButton(c, p, nil, "Quit immediately", a.forceQuit)
			})
		}
	})
}
