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
			Width:        1440,
			Height:       920,
			MinWidth:     1080,
			MinHeight:    700,
			StateKey:     "smashmem-desktop",
			LeftWidth:    232,
			LeftMinWidth: 200,
			LeftMaxWidth: 300,
			Theme:        a.frame,
			ContentTitle: a.windowTitle,
			Left: func(c *ui.Context) {
				ui.Column(c).Fill().Padding(sidebar.HeaderHeight(c), 0, 0, 0).Children(func() { a.sidebar(c) })
			},
			Content: func(c *ui.Context) {
				ui.Column(c).Fill().Padding(sidebar.HeaderHeight(c), 0, 0, 0).Children(func() { a.workspace(c) })
			},
		})
		win := shell.Window()
		a.notify = win.Invalidate
		win.OnClose(func(*mygo.CloseEvent) { a.shutdown() })

		// Optional menu bar tray icon (quick open, sync 4 agents, open /docs).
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
