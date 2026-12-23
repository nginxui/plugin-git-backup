// Command git-backup is the Nginx UI plugin that keeps the nginx
// configuration in a remote Git repository. It only ever pushes: nothing in
// the repository is applied to nginx.
package main

import (
	"context"
	"encoding/json"
	"os"
	"time"

	sdk "github.com/nginxui/plugin-sdk-go"
	"github.com/nginxui/plugin-sdk-go/protocol"

	"github.com/nginxui/plugin-git-backup/internal/backup"
)

// changeEvents are the events after which the configuration may differ. Files
// other than sites have no event of their own, but saving one reloads nginx.
var changeEvents = []string{"site.saved", "site.renamed", "site.deleted", "nginx.reloaded"}

// methodSettingsTest is behind the Test button of the settings form. SDK
// v0.1.2 has no field for it yet.
const methodSettingsTest = "plugin.settings.test"

// host forwards to the connection of the process, which exists only once the
// SDK serves.
type host struct{}

func (host) NginxConfigList(ctx context.Context) ([]string, error) {
	return sdk.CurrentHost().NginxConfigList(ctx)
}

func (host) NginxConfigGet(ctx context.Context, path string) (string, error) {
	return sdk.CurrentHost().NginxConfigGet(ctx, path)
}

func (host) Notify(ctx context.Context, level, title, content string, details any) error {
	return sdk.CurrentHost().Notify(ctx, level, title, content, details)
}

func (host) CronRegister(ctx context.Context, id, schedule, method string) error {
	return sdk.CurrentHost().CronRegister(ctx, id, schedule, method)
}

func (host) CronUnregister(ctx context.Context, id string) error {
	return sdk.CurrentHost().CronUnregister(ctx, id)
}

func main() {
	ctx, stop := context.WithCancel(context.Background())
	runner := backup.New(host{}, dataDir(), backup.DefaultTiming)
	stopped := make(chan struct{})

	events := map[string]sdk.EventHandler{}
	for _, event := range changeEvents {
		events[event] = func(context.Context, protocol.EventNotification) { runner.Changed() }
	}

	go func() {
		defer close(stopped)
		if waitReady(ctx) {
			// The host hands the saved settings over in the handshake and
			// calls plugin.configure only when they change.
			_ = runner.Configure(sdk.CurrentHost().Settings())
			runner.Run(ctx)
		}
	}()

	sdk.Serve(sdk.Plugin{
		Configure: func(_ context.Context, values map[string]any) error { return runner.Configure(values) },
		Events:    events,
		Methods: map[string]sdk.Handler{
			// The backup runs on its own, the host need not wait for it.
			backup.CronMethod: func(context.Context, json.RawMessage) (any, error) {
				runner.Now()
				return protocol.EmptyResult{}, nil
			},
			methodSettingsTest: func(ctx context.Context, raw json.RawMessage) (any, error) {
				var params struct {
					Settings map[string]any `json:"settings"`
				}
				if err := json.Unmarshal(raw, &params); err != nil {
					return nil, sdk.InvalidParams("the settings are not an object")
				}
				return runner.Test(ctx, params.Settings)
			},
		},
		Shutdown: func(ctx context.Context) error {
			stop()
			select {
			case <-stopped:
			case <-ctx.Done():
			case <-time.After(4 * time.Second):
			}
			return nil
		},
	})
}

// waitReady waits until the host accepts calls.
func waitReady(ctx context.Context) bool {
	for {
		if sdk.CurrentHost().Ready() {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func dataDir() string {
	if dir := os.Getenv(sdk.EnvPluginDataDir); dir != "" {
		return dir
	}
	return "."
}
