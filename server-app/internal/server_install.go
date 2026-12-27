package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const updateStageEnv = "NAS_PANEL_UPDATE_STAGE"
const updateStateFile = ".nas-panel-update-status.json"

// serverInstall tracks staged and backed-up files on the same filesystem for rollback on startup failure.
type serverInstall struct {
	Root        string `json:"root"`
	Stage       string `json:"stage"`
	Target      string `json:"target,omitempty"`
	Version     string `json:"version"`
	BinaryMoved bool   `json:"binaryMoved"`
	WebMoved    bool   `json:"webMoved"`
}

// serverPackageName selects the release archive name for the current OS and architecture.
func serverPackageName() (string, error) {
	osName := runtime.GOOS
	if osName == "darwin" {
		osName = "macos"
	}
	if (osName != "linux" && osName != "macos") || (runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64") {
		return "", errors.New("server self-update currently supports Linux and macOS amd64/arm64")
	}
	return "nas-panel-server-" + osName + "-" + runtime.GOARCH, nil
}

// serverInstallRoot requires the standard release layout to avoid overwriting arbitrary paths.
func serverInstallRoot(webDir string) (string, error) {
	if _, err := serverPackageName(); err != nil {
		return "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return "", err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return "", err
	}
	root := filepath.Dir(executable)
	web, err := filepath.Abs(webDir)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(web)
	if err != nil {
		return "", err
	}
	expectedWeb := filepath.Join(root, "web", "dist")
	if filepath.Base(executable) != "nas-panel-server" || resolved != expectedWeb {
		return "", errors.New("self-update requires the release layout: nas-panel-server and web/dist in the same installation directory")
	}
	for _, candidate := range []string{filepath.Join(root, "web"), expectedWeb} {
		info, err := os.Lstat(candidate)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("self-update refuses symlinked web directories")
		}
	}
	return root, nil
}

// prepareServerInstall verifies write permissions, archive contents, reported version, and shared library loading before swap.
func prepareServerInstall(ctx context.Context, root, version string, data []byte) (*serverInstall, error) {
	stage, err := os.MkdirTemp(root, ".nas-panel-update-")
	if err != nil {
		return nil, fmt.Errorf("installation directory is not writable; rerun install.sh with the service user: %w", err)
	}
	install := &serverInstall{Root: root, Stage: stage, Version: version}
	success := false
	defer func() {
		if !success {
			os.RemoveAll(stage)
		}
	}()
	probe, err := os.CreateTemp(filepath.Join(root, "web"), ".update-write-test-")
	if err != nil {
		return nil, fmt.Errorf("web directory is not writable: %w", err)
	}
	probe.Close()
	os.Remove(probe.Name())
	name, err := serverPackageName()
	if err != nil {
		return nil, err
	}
	if err := unpackServerRelease(data, filepath.Join(stage, "new"), name); err != nil {
		return nil, err
	}
	checkCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	output, err := exec.CommandContext(checkCtx, filepath.Join(stage, "new", "nas-panel-server"), "-version-json").Output()
	if err != nil {
		return nil, fmt.Errorf("new executable failed its startup check: %w", err)
	}
	var build BuildInfo
	if err := json.Unmarshal(output, &build); err != nil || build.Version != version {
		return nil, errors.New("downloaded executable version does not match release tag")
	}
	success = true
	return install, nil
}

// save persists transaction metadata required for rollback across restart.
func (p *serverInstall) save() error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(p.Stage, "transaction.json"), data, 0o600)
}

// swap replaces the binary and web UI, restoring any moved files on failure.
func (p *serverInstall) swap() error {
	if err := os.Rename(filepath.Join(p.Root, "nas-panel-server"), filepath.Join(p.Stage, "old-server")); err != nil {
		return err
	}
	p.BinaryMoved = true
	if err := os.Rename(filepath.Join(p.Stage, "new", "nas-panel-server"), filepath.Join(p.Root, "nas-panel-server")); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(p.Root, "web", "dist"), filepath.Join(p.Stage, "old-web")); err != nil {
		return err
	}
	p.WebMoved = true
	if err := os.Rename(filepath.Join(p.Stage, "new", "web", "dist"), filepath.Join(p.Root, "web", "dist")); err != nil {
		return err
	}
	return p.save()
}

func (p *serverInstall) targetName() string {
	if p.Target == "" {
		return "server"
	}
	return p.Target
}

// rollback restores the previous binary and web UI while preserving config and statistics.
func (p *serverInstall) rollback(cause error) error {
	var failures []error
	if p.WebMoved {
		if err := os.RemoveAll(filepath.Join(p.Root, "web", "dist")); err != nil {
			failures = append(failures, err)
		} else if err := os.Rename(filepath.Join(p.Stage, "old-web"), filepath.Join(p.Root, "web", "dist")); err != nil {
			failures = append(failures, err)
		}
	}
	if p.BinaryMoved {
		if err := os.Rename(filepath.Join(p.Stage, "old-server"), filepath.Join(p.Root, "nas-panel-server")); err != nil {
			failures = append(failures, err)
		}
	}
	if err := errors.Join(failures...); err != nil {
		return fmt.Errorf("rollback failed; backup retained at %s: %w", p.Stage, err)
	}
	state := ReleaseUpgradeStatus{Target: p.targetName(), Stage: "failed", Version: p.Version, Error: cause.Error()}
	if err := saveReleaseUpgradeStatus(p.Root, state); err != nil {
		return err
	}
	return os.RemoveAll(p.Stage)
}

// restart applies staged files and restarts in place, preserving PID, arguments, working directory, and systemd identity.
func (p *serverInstall) restart() error {
	err := p.swap()
	if err == nil {
		os.Setenv(updateStageEnv, p.Stage)
		err = replaceServerProcess(filepath.Join(p.Root, "nas-panel-server"))
	}
	os.Unsetenv(updateStageEnv)
	if rollbackErr := p.rollback(err); rollbackErr != nil {
		return errors.Join(err, rollbackErr)
	}
	return replaceServerProcess(filepath.Join(p.Root, "nas-panel-server"))
}

// startupInstall recovers a pending transaction from the internal environment variable within the install root.
func startupInstall() (*serverInstall, error) {
	stage := os.Getenv(updateStageEnv)
	if stage == "" {
		return nil, nil
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	root := filepath.Dir(executable)
	if filepath.Dir(stage) != root || !strings.HasPrefix(filepath.Base(stage), ".nas-panel-update-") {
		return nil, errors.New("invalid update transaction path")
	}
	data, err := os.ReadFile(filepath.Join(stage, "transaction.json"))
	if err != nil {
		return nil, err
	}
	var p serverInstall
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, err
	}
	if p.Root != root || p.Stage != stage || !p.BinaryMoved || !p.WebMoved {
		return nil, errors.New("invalid update transaction")
	}
	return &p, nil
}

// complete records success and removes backups once the new server starts listening.
func (p *serverInstall) complete() error {
	if err := saveReleaseUpgradeStatus(p.Root, ReleaseUpgradeStatus{Target: p.targetName(), Version: p.Version, Stage: "complete"}); err != nil {
		return err
	}
	os.Unsetenv(updateStageEnv)
	// Cleanup failure after success does not affect runtime; retain backup for manual inspection.
	_ = os.RemoveAll(p.Stage)
	return nil
}

// saveReleaseUpgradeStatus atomically persists upgrade status for the web UI after restart.
func saveReleaseUpgradeStatus(root string, state ReleaseUpgradeStatus) error {
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(root, ".update-status-")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, writeErr := temp.Write(data)
	syncErr := temp.Sync()
	closeErr := temp.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(root, updateStateFile))
}
