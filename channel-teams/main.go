package main

import (
	_ "embed"

	"github.com/fdbase/plugins/internal/channelkit"
)

//go:embed fdbase-extension.json
var embeddedManifest []byte

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.9.0"

func newAdapter() channelkit.ProviderAdapter {
	return &teamsAdapter{serviceURL: "https://smba.trafficmanager.net/teams"}
}

func main() {
	channelkit.RunMain(channelkit.CLISpec{
		Slug:         "channel-teams",
		Version:      Version,
		ManifestJSON: embeddedManifest,
		NewAdapter:   newAdapter,
	})
}
