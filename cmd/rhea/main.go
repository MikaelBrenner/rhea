package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/MikaelBrenner/rhea/internal/config"
	"github.com/MikaelBrenner/rhea/internal/server"
	"github.com/MikaelBrenner/rhea/internal/version"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	fs := flag.NewFlagSet("rhea", flag.ContinueOnError)
	defaultCfg := os.Getenv("RHEA_CONFIG")
	if defaultCfg == "" {
		defaultCfg = "rhea.toml"
	}

	var (
		configPath  string
		validate    bool
		showVersion bool
	)
	fs.StringVar(&configPath, "config", defaultCfg, "path to rhea.toml configuration file")
	fs.StringVar(&configPath, "c", defaultCfg, "path to rhea.toml configuration file (shorthand)")
	fs.BoolVar(&validate, "validate", false, "validate configuration file and exit")
	fs.BoolVar(&showVersion, "version", false, "print version information and exit")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	if showVersion {
		fmt.Println(version.String())
		return 0
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "rhea: configuration error: %v\n", err)
		return 1
	}

	if validate {
		fmt.Printf("rhea: configuration %q is valid (%d upstream(s))\n", configPath, len(cfg.Upstreams))
		return 0
	}

	logger := server.BuildLogger(cfg.Logging, os.Stdout)
	srv, err := server.New(configPath, cfg, logger)
	if err != nil {
		logger.Error("failed to initialize server", "error", err)
		return 1
	}

	if err := srv.Run(context.Background()); err != nil {
		logger.Error("server exited with error", "error", err)
		return 1
	}
	return 0
}
