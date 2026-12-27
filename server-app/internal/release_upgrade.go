package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ReleaseUpgradeStatus 描述下载、安装和重启任务，刷新页面后仍可查看。
type ReleaseUpgradeStatus struct {
	Busy    bool   `json:"busy"`
	Target  string `json:"target,omitempty"`
	Version string `json:"version,omitempty"`
	Stage   string `json:"stage"`
	Error   string `json:"error,omitempty"`
}

// ReleaseUpdater 将服务端升级和两种固件升级串行化。
type ReleaseUpdater struct {
	mu       sync.Mutex
	state    ReleaseUpgradeStatus
	server   *Server
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	client   *http.Client
	endpoint string
	restart  func(*serverInstall) error
}

// NewReleaseUpdater 创建升级管理器，并恢复上次服务端重启后的结果。
func NewReleaseUpdater(server *Server) *ReleaseUpdater {
	ctx, cancel := context.WithCancel(context.Background())
	u := &ReleaseUpdater{server: server, ctx: ctx, cancel: cancel, client: http.DefaultClient, endpoint: latestReleaseAPI, state: ReleaseUpgradeStatus{Stage: "idle"}}
	u.restoreStatus()
	return u
}

// restoreStatus 在进程启动及启动事务完成后读取持久化结果。
func (u *ReleaseUpdater) restoreStatus() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if root, err := serverInstallRoot(u.server.webDir); err == nil {
		if data, err := os.ReadFile(filepath.Join(root, updateStateFile)); err == nil {
			var state ReleaseUpgradeStatus
			if json.Unmarshal(data, &state) != nil {
				return
			}
			if state.Busy {
				state.Busy = false
				state.Stage = "failed"
				state.Error = "previous update was interrupted"
			}
			u.state = state
		}
	}
}

// Close 取消下载并等待任务结束，不让升级跨越服务退出。
func (u *ReleaseUpdater) Close() { u.mu.Lock(); u.cancel(); u.mu.Unlock(); u.wg.Wait() }

// Status 返回线程安全的升级状态副本。
func (u *ReleaseUpdater) Status() ReleaseUpgradeStatus {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.state
}

// stage 切换阶段供网页轮询。
func (u *ReleaseUpdater) stage(value string) { u.mu.Lock(); u.state.Stage = value; u.mu.Unlock() }

// Start 验证升级目标并后台下载，调用者不能指定任意下载地址。
func (u *ReleaseUpdater) Start(target, version string) error {
	if target != "server" && target != "gd32" && target != "all" {
		return errors.New("unknown update target")
	}
	if _, ok := releaseVersion(version); !ok {
		return errors.New("invalid release version")
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.ctx.Err() != nil {
		return errors.New("server is shutting down")
	}
	if u.state.Busy || u.server.firmware.Status().Busy {
		return errFirmwareBusy
	}
	needServer := target == "server" || target == "all"
	needGD32 := target == "gd32" || target == "all"
	if needServer {
		if u.restart == nil {
			return errors.New("server restart is unavailable")
		}
		if _, err := serverInstallRoot(u.server.webDir); err != nil {
			return err
		}
	}
	if needGD32 {
		if !u.server.firmware.Status().Available {
			return errDFUMissing
		}
		if u.server.panel == nil || !u.server.panel.Status().Connected {
			return errors.New("panel is not connected")
		}
	}
	u.state = ReleaseUpgradeStatus{Busy: true, Target: target, Version: version, Stage: "downloading"}
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		ctx, cancel := context.WithTimeout(u.ctx, 12*time.Minute)
		defer cancel()
		err := u.upgrade(ctx, target, version)
		u.mu.Lock()
		defer u.mu.Unlock()
		if err != nil {
			u.state.Busy = false
			u.state.Stage = "failed"
			u.state.Error = err.Error()
			return
		}
		if u.state.Stage != "restarting" {
			u.state.Busy = false
			u.state.Stage = "complete"
		}
	}()
	return nil
}

// StartLocalFirmware 与在线升级共享互斥入口，防止刷写途中重启服务器。
func (u *ReleaseUpdater) StartLocalFirmware(filename string, image []byte) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.state.Busy {
		return errFirmwareBusy
	}
	return u.server.firmware.Start(filename, image)
}

func (u *ReleaseUpdater) flashGD32AndAwaitVersion(ctx context.Context, image []byte, version string) error {
	if err := u.server.firmware.Start("nas-panel.bin", image); err != nil {
		return err
	}
	u.stage("installing")
	ticker := time.NewTicker(500 * time.Millisecond)
	var versionDeadline time.Time
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			status := u.server.firmware.Status()
			if status.Busy {
				continue
			}
			if status.Stage != "complete" {
				return fmt.Errorf("firmware update failed: %s", status.Error)
			}
			if u.server.panel != nil && u.server.panel.Status().FirmwareVersion == version {
				return nil
			}
			if versionDeadline.IsZero() {
				versionDeadline = time.Now().Add(45 * time.Second)
			}
			if time.Now().After(versionDeadline) {
				return errors.New("panel reconnected but did not report the expected firmware version")
			}
		}
	}
}

// upgrade 从 GitHub 重新验证用户所选正式版本后下载并执行升级；all 模式先刷写 GD32 再原地重启服务端。
func (u *ReleaseUpdater) upgrade(ctx context.Context, target, version string) error {
	needServer := target == "server" || target == "all"
	needGD32 := target == "gd32" || target == "all"

	serverCurrent := u.server.build.Version
	gd32Current := u.server.currentGD32Version()
	primaryCurrent := serverCurrent
	if target == "gd32" {
		primaryCurrent = gd32Current
	}
	release, err := fetchUpdate(ctx, u.client, u.endpoint, primaryCurrent)
	if err != nil {
		return err
	}
	if release.LatestVersion != version {
		return errors.New("release or installed version changed; check for updates again")
	}
	if needServer && compareRelease(serverCurrent, release.LatestVersion) != "available" {
		return errors.New("server version changed; check for updates again")
	}
	if needGD32 && compareRelease(gd32Current, release.LatestVersion) != "available" {
		return errors.New("panel firmware version changed; check for updates again")
	}

	var firmwareData []byte
	if needGD32 {
		firmwareData, err = downloadReleaseAsset(ctx, u.client, release, "firmware.zip")
		if err != nil {
			return err
		}
	}

	var root string
	var serverData []byte
	if needServer {
		root, err = serverInstallRoot(u.server.webDir)
		if err != nil {
			return err
		}
		packageName, err := serverPackageName()
		if err != nil {
			return err
		}
		serverData, err = downloadReleaseAsset(ctx, u.client, release, packageName+".tar.gz")
		if err != nil {
			return err
		}
	}

	u.stage("verifying")
	var firmwareImage []byte
	if needGD32 {
		firmwareImage, err = releaseFirmware(firmwareData)
		if err != nil {
			return err
		}
	}

	var install *serverInstall
	if needServer {
		install, err = prepareServerInstall(ctx, root, version, serverData)
		if err != nil {
			return err
		}
		install.Target = target
	}
	cleanupStage := func() {
		if install != nil {
			os.RemoveAll(install.Stage)
		}
	}

	if needGD32 {
		if err := u.flashGD32AndAwaitVersion(ctx, firmwareImage, version); err != nil {
			cleanupStage()
			return err
		}
	}

	if !needServer {
		return nil
	}
	if ctx.Err() != nil {
		cleanupStage()
		return ctx.Err()
	}
	u.stage("restarting")
	if err := saveReleaseUpgradeStatus(root, u.Status()); err != nil {
		cleanupStage()
		return err
	}
	if err := u.restart(install); err != nil {
		cleanupStage()
		return err
	}
	return nil
}

// sameOriginUpdate 拒绝跨站触发升级，沿用本地固件升级的访问约束。
func sameOriginUpdate(request *http.Request) bool {
	if request.Header.Get("Sec-Fetch-Site") == "cross-site" {
		return false
	}
	if origin := request.Header.Get("Origin"); origin != "" {
		parsed, err := url.Parse(origin)
		return err == nil && parsed.Host == request.Host
	}
	return true
}

// startReleaseUpgrade 只接受目标和已检查的版本，升级任务不绑定请求生命周期。
func (s *Server) startReleaseUpgrade(writer http.ResponseWriter, request *http.Request) {
	defer request.Body.Close()
	if !sameOriginUpdate(request) {
		writeError(writer, http.StatusForbidden, errors.New("update must originate from this server"))
		return
	}
	request.Body = http.MaxBytesReader(writer, request.Body, 1024)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	var input struct {
		Target  string `json:"target"`
		Version string `json:"version"`
	}
	if err := decoder.Decode(&input); err != nil {
		writeError(writer, http.StatusBadRequest, err)
		return
	}
	if err := s.upgrades.Start(input.Target, input.Version); err != nil {
		code := http.StatusBadRequest
		if errors.Is(err, errFirmwareBusy) {
			code = http.StatusConflict
		}
		writeError(writer, code, err)
		return
	}
	writeJSON(writer, http.StatusAccepted, s.upgrades.Status())
}
