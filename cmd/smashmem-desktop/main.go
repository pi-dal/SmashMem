package main

import (
	"fmt"
	"log"
	"os"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/icons/lucide"
	"github.com/oneo-me/onevra/source/shells/sidebar"
	"github.com/pi-dal/smashmem/internal/config"
)

var version = "0.1.26"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-V" || os.Args[1] == "version") {
		fmt.Printf("SmashMem %s\n", version)
		return
	}
	cfg, _ := config.Load()
	_ = config.EnsureSaved(cfg)
	a := newApplication(cfg.APIBaseURL())
	a.inShell = true
	a.page = pageGraph
	a.history = []location{{page: pageGraph, graph: graphLocation{scope: "diary"}}}
	a.historyIndex = 0
	mygo.App.SetName("SmashMem")

	var mainWin *mygo.Window
	requestGracefulQuit := func() {
		if mainWin != nil && !mainWin.IsDestroyed() && !mainWin.IsVisible() {
			mainWin.Show()
		}
		a.beginShutdown(
			func() { mygo.RunOnMain(func() { mygo.App.Quit() }) },
			func() { go mygo.RunOnMain(func() { mygo.App.Exit(0) }) },
		)
	}

	mygo.App.WhenReady(func() {
		// Set bespoke 3-layer obsidian Dock icon on macOS.
		_ = mygo.App.Dock.SetIcon(dockIconPNG())

		shell := sidebar.NewShell(sidebar.ShellOptions{
			Title:        "SmashMem",
			Width:        1360,
			Height:       840,
			MinWidth:     1040,
			MinHeight:    680,
			StateKey:     "smashmem-desktop-v2",
			LeftWidth:    sidebarWidth,
			LeftMinWidth: 196,
			LeftMaxWidth: 260,
			Theme:        a.frame,
			LeftHeader: func(c *ui.Context) {
				a.sidebarHistoryArrows(c, desktopPalette(c.Theme().Dark))
			},
			Left: func(c *ui.Context) {
				ui.Column(c).Fill().Background(desktopPalette(c.Theme().Dark).Sidebar).Padding(sidebar.HeaderHeight(c), 0, 0, 0).Children(func() { a.sidebar(c) })
			},
			Content: func(c *ui.Context) {
				ui.Box(c).Fill().Children(func() {
					// Leave the shell's draggable header clear on full-bleed pages.
					top := float32(0)
					if a.page == pageGraph || a.page == pageAPI || a.selectedThread != nil || a.noticeMsg != "" || a.errMsg != "" {
						top = sidebar.HeaderHeight(c)
					}
					ui.Column(c).Fill().Padding(top, 0, 0, 0).Background(desktopPalette(c.Theme().Dark).Canvas).Children(func() { a.workspace(c) })
					if a.jobsOpen {
						a.renderJobsPopover(c, desktopPalette(c.Theme().Dark))
					}
					if a.searchOpen {
						a.renderSearchModal(c, desktopPalette(c.Theme().Dark))
					}
				})
			},
		})
		win := shell.Window()
		mainWin = win
		a.notify = win.Invalidate
		a.onBootChange = func(show bool) {
			if show {
				shell.SetPage(func(c *ui.Context) {
					a.viewStageScreen(c, desktopPalette(c.Theme().Dark))
				})
				return
			}
			shell.SetPage(nil)
		}
		win.OnClose(func(e *mygo.CloseEvent) {
			if a.isShutdownDone() {
				return
			}
			if e != nil {
				e.PreventDefault()
			}
			requestGracefulQuit()
		})

		// Crisp template Menu Bar tray icon (zero "SM" text; native macOS light/dark tint + SVG menu icons).
		menu := mygo.NewMenu([]*mygo.MenuItem{
			{
				Label:    "SmashMem · Local Engine",
				Subtitle: cfg.APIAddr + " (PG 16)",
				Disabled: true,
				Icon:     menuIcon(smashBrandSVG),
			},
			mygo.Separator(),
			{
				Label:       "Open SmashMem",
				Accelerator: "CmdOrCtrl+O",
				Icon:        menuIcon(lucide.House()),
				Click:       func(*mygo.MenuItem, *mygo.Window) { win.Show() },
			},
			{
				Label:       "Quick Search",
				Accelerator: "CmdOrCtrl+K",
				Icon:        menuIcon(lucide.Search()),
				Click: func(*mygo.MenuItem, *mygo.Window) {
					win.Show()
					a.post(func() {
						a.searchOpen = true
						a.runGlobalSearch()
					})
				},
			},
			{
				Label: "Diary graph",
				Icon:  menuIcon(lucide.GitGraph()),
				Click: func(*mygo.MenuItem, *mygo.Window) {
					win.Show()
					a.post(func() { a.selectPage(pageGraph) })
				},
			},
			mygo.Separator(),
			{
				Label: "Sync Agent Sessions",
				Icon:  menuIcon(lucide.Download()),
				Click: func(*mygo.MenuItem, *mygo.Window) { a.runImport("all") },
			},
			{
				Label: "Open API Docs (/docs)",
				Icon:  menuIcon(lucide.ExternalLink()),
				Click: func(*mygo.MenuItem, *mygo.Window) { openURL(a.apiURL + "/docs") },
			},
			mygo.Separator(),
			{
				Label:       "Quit SmashMem",
				Accelerator: "CmdOrCtrl+Q",
				Click:       func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() },
			},
		})
		_, _ = mygo.NewTray(mygo.TrayOptions{
			ID:             "smashmem-tray",
			Icon:           trayTemplateIconPNG(),
			IconIsTemplate: true,
			ToolTip:        "SmashMem",
			Menu:           menu,
		})

		// Boot SmashMem engine directly in-process (or attach if headless smashmemd is already running).
		a.bootOrAttach(cfg)
	})

	mygo.App.OnBeforeQuit(func(e *mygo.QuitEvent) {
		if a.isShutdownDone() {
			return
		}
		if e != nil && e.SessionEnding {
			a.shutdown()
			return
		}
		if e != nil {
			e.PreventDefault()
		}
		requestGracefulQuit()
	})
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
