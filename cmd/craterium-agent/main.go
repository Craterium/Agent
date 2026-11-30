// Command craterium-agent runs Minecraft servers on a node for a Craterium
// panel. It dials the panel (no inbound port needed), runs the same server
// runtime as the panel's local node, and carries game traffic back to the
// panel's proxy over one stream per player.
package main

import (
	"cmp"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Craterium/Agent/internal/config"
	"github.com/Craterium/Agent/internal/link"
	"github.com/Craterium/Craterium/pkg/craterapi"
	"github.com/Craterium/Craterium/pkg/dockerapi"
	"github.com/Craterium/Craterium/pkg/hostinfo"
	"github.com/Craterium/Craterium/pkg/serverrt"
)

// version is set at build time (-X main.version=...).
var version = "dev"

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "craterium-agent:", err)
		os.Exit(1)
	}
}

func run() error {
	configPath := flag.String("config", cmp.Or(os.Getenv("CRATERIUM_AGENT_CONFIG"), "/etc/craterium-agent/config.toml"), "config file")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return nil
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	log := newLogger(cfg.Log)
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hostinfo.DockerSocket = cfg.DockerSocket
	hello := hostinfo.Describe(ctx, version, cfg.DataDir)
	l, err := link.New(cfg.PanelURL, cfg.Token, version, cfg.DataDir, log)
	if err != nil {
		return err
	}
	rt := serverrt.New(l.Store(), craterapi.New(version), log, cfg.DataDir, hello.Java, l.APIURL)
	if hello.Docker.Available {
		dc := dockerapi.New(dockerapi.SocketPath(cfg.DockerSocket))
		dctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		dh, err := serverrt.DetectDockerHost(dctx, dc, cfg.DataDir, cfg.DockerDataDir, log)
		cancel()
		if err != nil {
			log.Error("Docker runtime disabled", "err", err)
		} else {
			rt.SetDocker(dc, dh)
		}
	}
	l.SetRuntime(rt)
	// before any server starts: finish or roll back a restore a crash interrupted
	l.RecoverBackups(log)
	log.Info("craterium-agent starting", "version", version, "panel", cfg.PanelURL, "data_dir", cfg.DataDir,
		"docker", hello.Docker.Available, "java", len(hello.Java))

	l.Run(ctx)

	log.Info("stopping", "keep_servers_running", cfg.KeepServersRunning)
	rt.Shutdown(cfg.KeepServersRunning)
	return nil
}

func newLogger(c config.Log) *slog.Logger {
	var level slog.Level
	if err := level.UnmarshalText([]byte(c.Level)); err != nil {
		level = slog.LevelInfo
	}
	opts := &slog.HandlerOptions{Level: level}
	if c.Format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}
