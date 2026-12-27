package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/sstallion/go-hid"
)

var (
	version = "dev"
	commit  = "unknown"
)

// main restores the previous installation and re-execs it if an upgraded server fails to start.
func main() {
	pending, err := startupInstall()
	if err != nil {
		slog.Error("load update transaction", "error", err)
		os.Exit(1)
	}
	plan, err := runServer(func() error {
		if pending == nil {
			return nil
		}
		if err := pending.complete(); err != nil {
			return err
		}
		pending = nil
		return nil
	})
	if err != nil && pending != nil {
		os.Unsetenv(updateStageEnv)
		if rollbackErr := pending.rollback(err); rollbackErr == nil {
			err = replaceServerProcess(filepath.Join(pending.Root, "nas-panel-server"))
		} else {
			err = errors.Join(err, rollbackErr)
		}
	}
	if err == nil && plan != nil {
		err = plan.restart()
	}
	if err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}

// runServer closes HTTP, firmware tasks, and energy storage before returning any restart plan to main.
func runServer(ready func() error) (*serverInstall, error) {
	configPath := flag.String("config", "config.json", "configuration file path")
	webDirectory := flag.String("web-dir", "web/dist", "built Vue application directory")
	energyPath := flag.String("energy-file", "data/energy.json", "persistent energy data file")
	versionJSON := flag.Bool("version-json", false, "print build information and exit")
	debug := flag.Bool("debug", false, "enable debug logging")
	flag.Parse()
	if *versionJSON {
		return nil, json.NewEncoder(os.Stdout).Encode(BuildInfo{Version: version, Commit: commit})
	}

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	store, err := Load(*configPath)
	if err != nil {
		return nil, fmt.Errorf("load configuration: %w", err)
	}
	address := ":" + strconv.Itoa(int(store.Get().WebPort))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	collector := NewCollector(logger)
	go collector.Run(ctx)
	energyMeter, err := NewEnergyMeter(*energyPath, logger)
	if err != nil {
		return nil, fmt.Errorf("load energy data: %w", err)
	}
	defer func() {
		if err := energyMeter.Close(); err != nil {
			logger.Warn("flush energy data", "error", err)
		}
	}()

	if err := hid.Init(); err != nil {
		return nil, fmt.Errorf("initialize HID: %w", err)
	}
	defer func() {
		if err := hid.Exit(); err != nil {
			logger.Warn("finalize HID", "error", err)
		}
	}()
	buildInfo := BuildInfo{Version: version, Commit: commit}
	panelService := NewService(store, collector, energyMeter, buildInfo, logger)
	panelDone := make(chan struct{})
	go func() { defer close(panelDone); panelService.Run(ctx) }()
	defer func() { stop(); <-panelDone }()

	server := NewServer(store, collector, panelService, energyMeter, buildInfo, *webDirectory, logger)
	defer server.firmware.Close()
	defer server.upgrades.Close()
	plans := make(chan *serverInstall, 1)
	server.upgrades.restart = func(plan *serverInstall) error {
		select {
		case plans <- plan:
			stop()
			return nil
		default:
			return errors.New("restart already requested")
		}
	}
	if err := RunHTTPServer(ctx, address, server.Handler(), logger, func() error {
		if err := ready(); err != nil {
			return err
		}
		server.upgrades.restoreStatus()
		return nil
	}); err != nil {
		return nil, err
	}
	select {
	case plan := <-plans:
		return plan, nil
	default:
		return nil, nil
	}
}
