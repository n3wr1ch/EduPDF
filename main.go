package main

import (
	"embed"
	"encoding/json"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"

	"edufine-10mb/internal/updater"
)

//go:embed all:frontend/dist
var assets embed.FS

//go:embed wails.json
var wailsConfigJSON []byte

// buildVersion can optionally be injected at build time via -ldflags "-X main.buildVersion=1.x.y".
var buildVersion string

func resolveAppVersion() string {
	if v := updater.NormalizeVersion(buildVersion); v != "" {
		return v
	}
	var cfg struct {
		Info struct {
			ProductVersion string `json:"productVersion"`
		} `json:"info"`
	}
	if err := json.Unmarshal(wailsConfigJSON, &cfg); err == nil {
		if v := updater.NormalizeVersion(cfg.Info.ProductVersion); v != "" {
			return v
		}
	}
	return "1.0.0"
}

func main() {
	app := NewApp(resolveAppVersion())

	err := wails.Run(&options.App{
		Title:     "에듀PDF",
		Width:     780,
		Height:    700,
		MinWidth:  680,
		MinHeight: 620,
		AssetServer: &assetserver.Options{
			Assets:  assets,
			Handler: app.assetHandler(),
		},
		BackgroundColour: &options.RGBA{R: 246, G: 247, B: 251, A: 1},
		DragAndDrop: &options.DragAndDrop{
			EnableFileDrop:     true,
			DisableWebViewDrop: false,
		},
		OnStartup:  app.startup,
		OnShutdown: app.shutdown,
		Bind: []interface{}{
			app,
		},
	})

	if err != nil {
		println("Error:", err.Error())
		return
	}

	app.LaunchPendingUpdate()
}
