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
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Craterium/Agent/internal/config"
	"github.com/Craterium/Agent/internal/link"
	"github.com/Craterium/Craterium/pkg/craterapi"
	"github.com/Craterium/Craterium/pkg/dockerapi"
	"github.com/Craterium/Craterium/pkg/fileops"
	"github.com/Craterium/Craterium/pkg/hostinfo"
	"github.com/Craterium/Craterium/pkg/nodeapi"
	"github.com/Craterium/Craterium/pkg/selfupdate"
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
	// an update helper container runs the new binary in this mode (pkg/selfupdate)
	if len(os.Args) == 3 && os.Args[1] == selfupdate.HelperFlag {
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		return selfupdate.Helper(ctx, dockerapi.New("/var/run/docker.sock"), os.Args[2], log)
	}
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
	fileops.UserAgent = "Craterium-Agent/" + version + " (+https://github.com/Craterium/Agent)"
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

	// updates: the panel asks (agent.update); the agent installs its own
	// verified release, answers, and restarts with its servers left running
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	src := &selfupdate.Source{Repo: "Craterium/Agent", Project: "craterium-agent"}
	// a fork or mirror: its own release API and keys
	src.API = os.Getenv("CRATERIUM_AGENT_UPDATE_API")
	if v := os.Getenv("CRATERIUM_AGENT_UPDATE_KEYS"); v != "" {
		src.Keys = append(append([]string(nil), selfupdate.TrustedKeys...), strings.Split(v, ",")...)
	}
	self := selfupdate.NewSelf(src, version, serverrt.SelfContainer(), dockerapi.SocketPath(cfg.DockerSocket))
	restartWith, restarting := "", false
	var updMu sync.Mutex
	l.OnUpdate = func(ctx context.Context, in nodeapi.AgentUpdate) (nodeapi.AgentUpdateResult, error) {
		updMu.Lock()
		defer updMu.Unlock()
		res := nodeapi.AgentUpdateResult{Current: version, Mode: self.Mode, Blocked: self.Blocked}
		if restarting {
			res.Started = true
			return res, nil
		}
		rel, err := self.Src.Latest(ctx, version, in.Prerelease)
		if err != nil {
			return res, fmt.Errorf("check for updates: %w", err)
		}
		if rel == nil {
			return res, nil
		}
		res.Latest = rel.Version
		if in.CheckOnly || self.Mode == selfupdate.ModeNone {
			return res, nil
		}
		log.Info("installing update", "from", version, "to", rel.Version, "mode", self.Mode)
		exe, err := self.Install(ctx, rel)
		if err != nil {
			return res, err
		}
		res.Started, restarting = true, true
		if exe != "" {
			restartWith = exe
			// let the reply reach the panel, then restart
			time.AfterFunc(time.Second, stopRun)
		}
		return res, nil
	}
	// before any server starts: finish or roll back a restore a crash interrupted
	l.RecoverBackups(log)
	log.Info("craterium-agent starting", "version", version, "panel", cfg.PanelURL, "data_dir", cfg.DataDir,
		"docker", hello.Docker.Available, "java", len(hello.Java))

	l.Run(runCtx)

	updMu.Lock()
	keep := cfg.KeepServersRunning || restarting // an update never takes the servers down
	exe := restartWith
	updMu.Unlock()
	log.Info("stopping", "keep_servers_running", keep)
	rt.Shutdown(keep)
	if exe != "" {
		stop()
		return selfupdate.Reexec(exe) // returns only if the exec failed
	}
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
