package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/lucasdevco/tokenhub/internal/bootstrap/server"
	"github.com/lucasdevco/tokenhub/internal/infra/buildinfo"
)

func main() {
	configPath := flag.String("config", "", "optional TOML configuration file")
	logColor := flag.String("log-color", "", "colored log output: auto, always, never (env TOKENHUB_LOG_COLOR)")
	showVersion := flag.Bool("version", false, "print version and build information")
	flag.Parse()

	if *showVersion {
		bi := buildinfo.CurrentBuildInfo()
		fmt.Printf("tokenhub-server %s (built %s)\n", bi.Summary(), bi.BuildTime)
		return
	}

	resolvedPath := strings.TrimSpace(*configPath)
	if resolvedPath == "" {
		resolvedPath = server.ResolveDefaultConfigPath()
	}
	cfg, err := server.LoadConfig(resolvedPath)
	if err != nil {
		log.Fatal(err)
	}
	if strings.TrimSpace(*logColor) != "" {
		cfg.LogColor = strings.TrimSpace(*logColor)
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	app, err := server.New(ctx, cfg)
	if err != nil {
		log.Fatal(err)
	}
	app.SetBannerOutput(os.Stderr)
	if err := app.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
