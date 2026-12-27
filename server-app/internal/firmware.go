package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type firmwarePanel interface {
	Status() Status
	configuredSerial() string
	suspendFirmware(context.Context, bool, string) error
	resumeFirmware()
}

// FirmwareStatus stores the upgrade state so progress remains visible after page reloads.
type FirmwareStatus struct {
	Available bool   `json:"available"`
	Busy      bool   `json:"busy"`
	Stage     string `json:"stage"`
	Progress  int    `json:"progress"`
	Filename  string `json:"filename,omitempty"`
	Serial    string `json:"serial,omitempty"`
	Error     string `json:"error,omitempty"`
	Log       string `json:"log,omitempty"`
}

// FirmwareUpdater serializes DFU tasks independently of the HTTP upload request lifecycle.
type FirmwareUpdater struct {
	mu     sync.Mutex
	state  FirmwareStatus
	panel  firmwarePanel
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	lookup func(string) (string, error)
	run    func(context.Context, string, []string, io.Writer) error
}

// NewFirmwareUpdater creates an upgrade manager independent of HTTP requests.
func NewFirmwareUpdater(panel firmwarePanel) *FirmwareUpdater {
	ctx, cancel := context.WithCancel(context.Background())
	return &FirmwareUpdater{panel: panel, ctx: ctx, cancel: cancel, lookup: exec.LookPath, run: runDFUCommand, state: FirmwareStatus{Stage: "idle"}}
}

// Close cancels and waits for active upgrade tasks so subprocesses do not write after exit.
func (u *FirmwareUpdater) Close() {
	u.mu.Lock()
	u.cancel()
	u.mu.Unlock()
	u.wg.Wait()
}

// Status returns a copy of the upgrade state along with dfu-util availability.
func (u *FirmwareUpdater) Status() FirmwareStatus {
	u.mu.Lock()
	result := u.state
	u.mu.Unlock()
	_, err := u.lookup("dfu-util")
	result.Available = err == nil
	return result
}

var errFirmwareBusy = errors.New("a firmware update is already running")
var errDFUMissing = errors.New("install dfu-util on the server and add it to PATH")

// Start validates the image and dependencies before launching the single background upgrade task.
func (u *FirmwareUpdater) Start(filename string, image []byte) error {
	if strings.EqualFold(filepath.Ext(filename), ".bin") == false {
		return errors.New("select an APP .bin file")
	}
	if err := validateFirmware(image); err != nil {
		return err
	}
	executable, err := u.lookup("dfu-util")
	if err != nil {
		return errDFUMissing
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.ctx.Err() != nil {
		return errors.New("server is shutting down")
	}
	if u.state.Busy {
		return errFirmwareBusy
	}
	u.state = FirmwareStatus{Busy: true, Available: true, Stage: "preparing", Filename: filepath.Base(filename)}
	image = append([]byte(nil), image...)
	u.wg.Add(1)
	go func() {
		defer u.wg.Done()
		ctx, cancel := context.WithTimeout(u.ctx, 5*time.Minute)
		defer cancel()
		err := u.update(ctx, executable, image)
		u.mu.Lock()
		defer u.mu.Unlock()
		u.state.Busy = false
		if err != nil {
			u.state.Stage = "failed"
			u.state.Error = err.Error()
			return
		}
		u.state.Stage = "complete"
		u.state.Progress = 100
	}()
	return nil
}

// stage switches the active stage and resets its progress percentage.
func (u *FirmwareUpdater) stage(stage string) {
	u.mu.Lock()
	u.state.Stage = stage
	u.state.Progress = 0
	u.mu.Unlock()
}

// update downloads the image and manifest, reporting success only after valid HID traffic resumes on the same device.
func (u *FirmwareUpdater) update(ctx context.Context, executable string, image []byte) error {
	directory, err := os.MkdirTemp("", "nas-panel-dfu-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(directory)
	packagePath := filepath.Join(directory, "image.dfu")
	manifestPath := filepath.Join(directory, "manifest.bin")
	if err := os.WriteFile(packagePath, firmwarePackage(image), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(manifestPath, nil, 0o600); err != nil {
		return err
	}

	status := u.panel.Status()
	serial := u.panel.configuredSerial()
	if status.Connected {
		serial = status.Serial
	}
	devices, err := u.devices(ctx, executable)
	if err != nil {
		return err
	}
	serial, inDFU, err := selectDFUTarget(devices, serial)
	if err != nil {
		return err
	}
	if inDFU == false && status.Connected == false {
		return errors.New("panel not connected; enter bootloader mode and retry")
	}
	if serial == "" || strings.ContainsAny(serial, ",\r\n") {
		return errors.New("cannot identify the panel serial number")
	}
	u.mu.Lock()
	u.state.Serial = serial
	u.mu.Unlock()
	u.stage("entering")
	defer u.panel.resumeFirmware()
	pauseCtx, pauseCancel := context.WithTimeout(ctx, 12*time.Second)
	err = u.panel.suspendFirmware(pauseCtx, inDFU == false, serial)
	pauseCancel()
	if err != nil {
		return err
	}
	u.stage("waiting_dfu")
	discoveryCtx, discoveryCancel := context.WithTimeout(ctx, 20*time.Second)
	defer discoveryCancel()
	for {
		devices, err = u.devices(discoveryCtx, executable)
		if err != nil {
			return err
		}
		_, found, selectErr := selectDFUTarget(devices, serial)
		if selectErr != nil {
			return selectErr
		}
		if found {
			break
		}
		if wait(discoveryCtx, 500*time.Millisecond) == false {
			return errors.New("DFU device did not appear; older APP firmware may require manual bootloader entry")
		}
	}
	args := []string{"-d", ",3939:3927", "-a", "0", "-S", "," + serial}
	u.stage("programming")
	output := &firmwareOutput{updater: u, progress: true}
	if err := u.run(ctx, executable, append(append([]string{}, args...), "-D", packagePath), output); err != nil {
		return fmt.Errorf("DFU download failed: %w", err)
	}
	u.stage("verifying")
	output.progress = false
	reconnectAfter := time.Now()
	err = u.run(ctx, executable, append(append([]string{}, args...), "-s", "0x08008000:leave:force", "-D", manifestPath), output)
	var exitError *exec.ExitError
	if err != nil && (errors.As(err, &exitError) == false || exitError.ExitCode() != 74) {
		return fmt.Errorf("DFU verification failed: %w", err)
	}
	u.stage("reconnecting")
	u.panel.resumeFirmware()
	reconnectCtx, reconnectCancel := context.WithTimeout(ctx, 30*time.Second)
	defer reconnectCancel()
	return waitForFirmwareHID(reconnectCtx, u.panel, serial, reconnectAfter)
}

// waitForFirmwareHID requires a new valid HID reply from the target panel instead of trusting stale state.
func waitForFirmwareHID(ctx context.Context, panel firmwarePanel, serial string, after time.Time) error {
	for ctx.Err() == nil {
		status := panel.Status()
		if status.Connected && status.Serial == serial && status.LastSeen.After(after) {
			return nil
		}
		if wait(ctx, 250*time.Millisecond) == false {
			break
		}
	}
	return errors.New("no valid HID response after DFU; firmware verification or restart may have failed")
}

var dfuSerialPattern = regexp.MustCompile(`serial="([^"]*)"`)

// devices lists only this project's DFU targets and ignores other vendors or runtime devices.
func (u *FirmwareUpdater) devices(ctx context.Context, executable string) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	output := &limitedOutput{}
	if err := u.run(ctx, executable, []string{"-d", ",3939:3927", "-a", "0", "-l"}, output); err != nil {
		return nil, fmt.Errorf("list DFU devices: %w; %s", err, output.text)
	}
	var serials []string
	for _, line := range strings.Split(output.text, "\n") {
		if strings.Contains(line, "Found DFU: [3939:3927]") == false || strings.Contains(line, "alt=0,") == false {
			continue
		}
		match := dfuSerialPattern.FindStringSubmatch(line)
		if match == nil || match[1] == "" {
			return nil, errors.New("DFU device has no readable serial; check USB permissions")
		}
		serials = append(serials, match[1])
	}
	return serials, nil
}

// selectDFUTarget strictly matches by serial; in recovery mode with no serial, only a single device is allowed.
func selectDFUTarget(devices []string, wanted string) (string, bool, error) {
	if wanted == "" {
		if len(devices) != 1 {
			return "", false, errors.New("connect one panel or configure panelSerial before upgrading")
		}
		return devices[0], true, nil
	}
	matches := 0
	for _, serial := range devices {
		if serial == wanted {
			matches++
		}
	}
	if matches > 1 {
		return wanted, false, errors.New("multiple DFU devices share the selected serial")
	}
	return wanted, matches == 1, nil
}

// runDFUCommand executes fixed arguments without a shell and stops the subprocess on cancellation or timeout.
func runDFUCommand(ctx context.Context, executable string, args []string, output io.Writer) error {
	command := exec.CommandContext(ctx, executable, args...)
	command.Stdout = output
	command.Stderr = output
	command.WaitDelay = 2 * time.Second
	return command.Run()
}

type limitedOutput struct{ text string }

// Write retains only the trailing log bytes to bound memory usage.
func (w *limitedOutput) Write(data []byte) (int, error) {
	w.text += string(data)
	if len(w.text) > 8192 {
		w.text = w.text[len(w.text)-8192:]
	}
	return len(data), nil
}

type firmwareOutput struct {
	updater   *FirmwareUpdater
	progress  bool
	pending   string
	history   string
	current   string
	pendingCR bool
}

var dfuProgressPattern = regexp.MustCompile(`(Erase|Download)\s*\[[^\]]*\]\s*([0-9]+)%`)

// Write collects logs and parses dfu-util erase/download percentages, handling chunked output and carriage returns.
func (w *firmwareOutput) Write(data []byte) (int, error) {
	u := w.updater
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, value := range data {
		if w.pendingCR {
			if value == '\n' {
				w.history += w.current + "\n"
				w.current = ""
				w.pendingCR = false
				continue
			}
			w.current = ""
			w.pendingCR = false
		}
		switch value {
		case '\r':
			w.pendingCR = true
		case '\n':
			w.history += w.current + "\n"
			w.current = ""
		default:
			w.current += string(value)
		}
	}
	if len(w.history) > 8192 {
		w.history = w.history[len(w.history)-8192:]
	}
	u.state.Log = w.history + w.current
	if len(u.state.Log) > 8192 {
		u.state.Log = u.state.Log[len(u.state.Log)-8192:]
	}
	if w.progress {
		w.pending += string(data)
		matches := dfuProgressPattern.FindAllStringSubmatch(w.pending, -1)
		if len(matches) > 0 {
			match := matches[len(matches)-1]
			u.state.Stage = "programming"
			if match[1] == "Erase" {
				u.state.Stage = "erasing"
			}
			value, _ := strconv.Atoi(match[2])
			u.state.Progress = min(value, 100)
		}
		if len(w.pending) > 1024 {
			w.pending = w.pending[len(w.pending)-1024:]
		}
	}
	return len(data), nil
}
