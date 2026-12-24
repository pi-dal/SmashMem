package main

import (
	"log"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"
	"github.com/oneo-me/onevra/source/shells/sidebar"
	"github.com/pi-dal/smashmem/internal/config"
)

func main() {
	cfg, _ := config.Load()
	a := newApplication(cfg.APIBaseURL())
	mygo.App.SetName("SmashMem")

	mygo.App.WhenReady(func() {
		shell := sidebar.NewShell(sidebar.ShellOptions{
			Title:        "SmashMem",
			Width:        1360,
			Height:       840,
			MinWidth:     1040,
			MinHeight:    680,
			StateKey:     "smashmem-desktop-v2",
			LeftWidth:    216,
			LeftMinWidth: 196,
			LeftMaxWidth: 260,
			Theme:        a.frame,
			Left: func(c *ui.Context) {
				ui.Column(c).Fill().Padding(sidebar.HeaderHeight(c), 0, 0, 0).Children(func() { a.sidebar(c) })
			},
			Content: func(c *ui.Context) {
				ui.Box(c).Fill().Children(func() {
					a.workspace(c)
					if a.jobsOpen {
						a.renderJobsPopover(c, nmemPalette(c.Theme().Dark))
					}
					if a.searchOpen {
						a.renderSearchModal(c, nmemPalette(c.Theme().Dark))
					}
				})
			},
		})
		win := shell.Window()
		a.notify = win.Invalidate
		win.OnClose(func(*mygo.CloseEvent) { a.shutdown() })

		// Menu bar tray icon
		menu := mygo.NewMenu([]*mygo.MenuItem{
			{Label: "Open SmashMem", Click: func(*mygo.MenuItem, *mygo.Window) { win.Show() }},
			{Label: "Sync Agent Sessions (pi/codex/claude/agy)", Click: func(*mygo.MenuItem, *mygo.Window) { a.runImport("all") }},
			{Label: "Open API Docs (/docs)", Click: func(*mygo.MenuItem, *mygo.Window) { openURL(a.apiURL + "/docs") }},
			mygo.Separator(),
			{Label: "Quit SmashMem", Click: func(*mygo.MenuItem, *mygo.Window) { mygo.App.Quit() }},
		})
		_, _ = mygo.NewTray(mygo.TrayOptions{
			ID:      "smashmem-tray",
			Title:   "SM",
			ToolTip: "SmashMem Three-Layer Graph Memory",
			Menu:    menu,
		})

		a.refreshAll()
	})

	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) { a.shutdown() })
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
