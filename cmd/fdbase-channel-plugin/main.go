package main

import (
	"fmt"
	"io"
	"os"
)

// Version is injected at release build time via -ldflags "-X main.Version=...".
var Version = "0.9.0"

const deprecationNotice = "fdbase-channel-plugin (7-in-1) has been retired per DECISIONS #24 (one integration = one plugin).\n" +
	"Run the standalone per-channel executable instead:\n" +
	"  channel-slack | channel-telegram | channel-dingtalk | channel-wechat-clawbot |\n" +
	"  channel-discord | channel-whatsapp-cloud | channel-teams |\n" +
	"  channel-feishu | channel-wecom | channel-email\n"

func run(args []string, stdout, stderr io.Writer) int {
	for _, a := range args {
		if a == "--version" || a == "-version" {
			fmt.Fprintf(stdout, "fdbase-channel-plugin %s (deprecated)\n", Version)
			return 0
		}
	}
	fmt.Fprint(stderr, deprecationNotice)
	return 2
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
