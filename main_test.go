package main

import (
	"io/fs"
	"testing"

	"colab-gui/internal/service"

	"github.com/egoist/mygo"
)

func TestMyGoBindingAndEmbeddedAssets(t *testing.T) {
	webFS, err := fs.Sub(webAssets, "web")
	if err != nil {
		t.Fatalf("fs.Sub(web): %v", err)
	}
	for _, name := range []string{"index.html", "styles.css", "app.js"} {
		if _, err := fs.Stat(webFS, name); err != nil {
			t.Fatalf("missing embedded asset %q: %v", name, err)
		}
	}

	appSvc, err := service.NewColabApp(mygoEventSink{})
	if err != nil {
		t.Fatalf("NewColabApp: %v", err)
	}
	defer appSvc.Close()

	// Panics if any exported method signature is unsupported by mygo IPC.
	mygo.Bind(appSvc)
}
