package main

import (
	"context"
	"embed"
	"io/fs"
	"log"

	"colab-gui/internal/service"

	"github.com/egoist/mygo"
)

//go:embed all:web
var webAssets embed.FS

//go:embed assets/icon.png
var appIconPNG []byte

// appVersion is overridden at release build time via:
// -ldflags "-X main.appVersion=1.0.x"
var appVersion = "1.0.3"

var (
	eventState  = mygo.NewEvent[service.AppState]("state")
	eventLog    = mygo.NewEvent[service.LogEntry]("log")
	eventNotice = mygo.NewEvent[service.Notice]("notify")
)

type mygoEventSink struct{}

func (mygoEventSink) EmitState(state service.AppState) {
	eventState.Broadcast(state)
}

func (mygoEventSink) EmitLog(entry service.LogEntry) {
	eventLog.Broadcast(entry)
}

func (mygoEventSink) EmitNotice(notice service.Notice) {
	eventNotice.Broadcast(notice)
}

func (mygoEventSink) PickNotebookFile(ctx context.Context) (string, error) {
	paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
		Parent: mygo.CallerWindow(ctx),
		Title:  "选择 Jupyter Notebook (.ipynb)",
		Filters: []mygo.FileFilter{
			{Name: "Jupyter Notebook", Extensions: []string{"ipynb"}},
		},
	})
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return paths[0], nil
}

func main() {
	mygo.App.SetName("Colab Studio")
	mygo.App.SetVersion(appVersion)

	webFS, err := fs.Sub(webAssets, "web")
	if err != nil {
		log.Fatalf("load embedded web assets: %v", err)
	}
	mygo.SetFrontend(webFS)

	appSvc, err := service.NewColabApp(mygoEventSink{})
	if err != nil {
		log.Fatalf("init colab app service: %v", err)
	}
	defer appSvc.Close()

	mygo.Bind(appSvc)

	mygo.App.OnQuit(func() {
		appSvc.Close()
	})

	mygo.App.WhenReady(func() {
		win := mygo.NewWindow(mygo.WindowOptions{
			Title:     "Colab Studio — 机器管理 · 保活 · SSH/端口转发",
			URL:       "/",
			Width:     1180,
			Height:    780,
			MinWidth:  920,
			MinHeight: 620,
		})
		_ = win.SetIcon(appIconPNG)
	})

	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
}
