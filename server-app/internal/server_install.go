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

// serverInstall 记录同一文件系统上的暂存及旧文件，启动失败时可恢复。
type serverInstall struct {
	Root        string `json:"root"`
	Stage       string `json:"stage"`
	Target      string `json:"target,omitempty"`
	Version     string `json:"version"`
	BinaryMoved bool   `json:"binaryMoved"`
	WebMoved    bool   `json:"webMoved"`
}

// serverPackageName 按运行平台选择发行包。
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

// serverInstallRoot 要求程序和网页使用发行包布局，避免覆盖自定义路径。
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

// prepareServerInstall 在替换前检查权限、包内容、实际版本和动态库加载。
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

// save 保存重启恢复需要的事务信息。
func (p *serverInstall) save() error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(p.Stage, "transaction.json"), data, 0o600)
}

// swap 替换程序和网页；任一步失败均恢复已移动的旧文件。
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

// rollback 恢复程序及网页，保留配置和统计数据。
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

// restart 应用暂存文件后原地重启，保留 PID、参数、工作目录和 systemd 服务身份。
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

// startupInstall 从内部重启环境恢复事务，仅接受当前安装目录的暂存目录。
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

// complete 在新服务成功监听后记录成功并清理备份。
func (p *serverInstall) complete() error {
	if err := saveReleaseUpgradeStatus(p.Root, ReleaseUpgradeStatus{Target: p.targetName(), Version: p.Version, Stage: "complete"}); err != nil {
		return err
	}
	os.Unsetenv(updateStageEnv)
	// 成功后清理失败不影响运行，保留备份便于人工检查。
	_ = os.RemoveAll(p.Stage)
	return nil
}

// saveReleaseUpgradeStatus 原子保存升级结果，供重启后的网页查询。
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
