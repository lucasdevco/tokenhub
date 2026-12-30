package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/lucasdevco/tokenhub/internal/bootstrap/local"
	"github.com/lucasdevco/tokenhub/internal/infra/buildinfo"
	"github.com/lucasdevco/tokenhub/internal/infra/logging"
)

func main() {
	configPath := flag.String("config", local.ResolveDefaultConfigPath(), "configuration file")
	listenAddr := flag.String("listen", "127.0.0.1:5602", "loopback management address")
	logColor := flag.String("log-color", "", "colored log output: auto, always, never (env TOKENHUB_LOG_COLOR)")
	showVersion := flag.Bool("version", false, "print version and build information")
	flag.Parse()

	if *showVersion {
		bi := buildinfo.CurrentBuildInfo()
		fmt.Printf("tokenhub %s (built %s)\n", bi.Summary(), bi.BuildTime)
		return
	}

	if flag.NArg() > 1 {
		flag.Usage()
		os.Exit(2)
	}
	if flag.NArg() == 1 {
		*configPath = flag.Arg(0)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	if !logging.ValidColorMode(*logColor) {
		log.Fatalf("invalid -log-color %q (expected auto, always, or never)", *logColor)
	}

	app, err := local.NewApp(local.AppOptions{
		ConfigPath:    *configPath,
		ListenAddress: *listenAddr,
		LogColor:      *logColor,
		BannerOutput:  os.Stderr,
	})
	if err != nil {
		log.Fatal(err)
	}
	if err := app.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
