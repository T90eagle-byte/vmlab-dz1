// Command vmlab-gui is the local Wails window of the VM NS3 Lab orchestrator.
// All operations are called through internal/gui, which is a thin adapter over
// the same core used by the command-line interface.
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/wailsapp/wails/v2"
	"github.com/wailsapp/wails/v2/pkg/options"
	"github.com/wailsapp/wails/v2/pkg/options/assetserver"
	"github.com/wailsapp/wails/v2/pkg/runtime"

	"vmlab/internal/gui"
)

//go:embed all:frontend/dist
var assets embed.FS

func main() {
	root := flag.String("root", envOr("VMLAB_ROOT", "."), "data root that contains projects")
	plans := flag.String("plans", "examples", "directory with experiment plans")
	config := flag.String("config", filepath.Join("examples", "lab.json"), "default lab configuration")
	script := flag.String("build-script", filepath.Join("stand", "build-model.sh"), "ns-3 build script")
	scenario := flag.String("scenario", filepath.Join("stand", "vmlab-gateway.cc"), "ns-3 scenario source")
	flag.Parse()

	var contextMu sync.Mutex
	var wailsContext context.Context
	adapter, err := gui.New(*root, *plans, *config, *script, *scenario, func(name string, data any) {
		contextMu.Lock()
		ctx := wailsContext
		contextMu.Unlock()
		if ctx != nil {
			runtime.EventsEmit(ctx, name, data)
		}
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	err = wails.Run(&options.App{
		Title:  "VM NS3 Lab",
		Width:  1280,
		Height: 860,
		AssetServer: &assetserver.Options{
			Assets: assets,
		},
		OnStartup: func(ctx context.Context) {
			contextMu.Lock()
			wailsContext = ctx
			contextMu.Unlock()
			adapter.SetContext(ctx)
		},
		OnBeforeClose: func(ctx context.Context) bool {
			if adapter.CurrentOperation() == "" {
				return false
			}
			runtime.EventsEmit(ctx, "close-blocked")
			return true
		},
		Bind: []any{adapter},
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}
