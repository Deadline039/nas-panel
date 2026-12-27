package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestParseSMART verifies parsed fields, health warnings, and failure diagnostics from smartctl output.
func TestParseSMART(t *testing.T) {
	tests := []struct {
		name, data, stderr string
		commandErr         error
		want               smartResult
		errorText          string
	}{
		{name: "WD Blue", data: `{"smartctl":{"exit_status":0},"smart_status":{"passed":true},"temperature":{"current":35},"power_on_time":{"hours":29052},"power_cycle_count":2205,"ata_smart_attributes":{"table":[{"id":4,"name":"Start_Stop_Count","value":94,"raw":{"value":6263}}]}}`, want: smartResult{healthKnown: true, temperature: 35, hours: 29052, cycles: 6263}},
		{name: "health failure retains metrics", data: `{"smartctl":{"exit_status":8},"smart_status":{"passed":false},"temperature":{"current":38},"power_on_time":{"hours":20},"power_cycle_count":1,"ata_smart_attributes":{"table":[{"id":4,"raw":{"value":3}}]}}`, commandErr: errors.New("exit status 8"), want: smartResult{healthKnown: true, temperature: 38, status: 2, hours: 20, cycles: 3}},
		{name: "missing start stop count", data: `{"smart_status":{"passed":true},"power_cycle_count":2205,"ata_smart_attributes":{"table":[{"id":12,"raw":{"value":2205}},{"id":193,"raw":{"value":24209}}]}}`, want: smartResult{healthKnown: true}},
		{name: "zero start stop count", data: `{"smart_status":{"passed":true},"power_cycle_count":10,"ata_smart_attributes":{"table":[{"id":4,"raw":{"value":0}}]}}`, want: smartResult{healthKnown: true}},
		{name: "start stop count saturation", data: `{"smart_status":{"passed":true},"ata_smart_attributes":{"table":[{"id":4,"raw":{"value":4294967296}}]}}`, want: smartResult{healthKnown: true, cycles: 4294967295}},
		{name: "permission", data: `{"smartctl":{"exit_status":2,"messages":[{"string":"Smartctl open device: /dev/sdb failed: Permission denied","severity":"error"}]}}`, commandErr: errors.New("exit status 2"), errorText: "Permission denied"},
		{name: "missing binary", commandErr: errors.New("smartctl: executable file not found in PATH"), errorText: "not found in PATH"},
		{name: "stderr", commandErr: errors.New("exit status 1"), stderr: "unsupported option -j", errorText: "unsupported option -j"},
		{name: "malformed", data: `not json`, stderr: "old smartctl", errorText: "invalid smartctl JSON"},
		{name: "empty success", data: `{}`, errorText: "SMART fields unavailable"},
		{name: "new drive with zero counters", data: `{"smart_status":{"passed":true},"power_on_time":{"hours":0},"power_cycle_count":0}`, want: smartResult{healthKnown: true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := parseSMART([]byte(tt.data), tt.stderr, tt.commandErr)
			if tt.errorText != "" {
				if err == nil || strings.Contains(err.Error(), tt.errorText) == false {
					t.Fatalf("expected %q, got %v", tt.errorText, err)
				}
				return
			}
			if err != nil || result != tt.want {
				t.Fatalf("got %+v, %v; want %+v", result, err, tt.want)
			}
		})
	}
}

// TestSMARTStandby verifies standby detection is not confused with permission errors.
func TestSMARTStandby(t *testing.T) {
	for _, data := range []string{
		`{"smartctl":{"exit_status":2},"power_mode":{"name":"STANDBY"}}`,
		`{"smartctl":{"exit_status":2},"power_mode":{"name":"SLEEP"}}`,
		`{"smartctl":{"exit_status":2,"messages":[{"string":"Device is in STANDBY (OS) mode, exit(2)"}]}}`,
		`{"smartctl":{"exit_status":2,"messages":[{"string":"Device is in STANDBY mode, exit(2)"}]}}`,
	} {
		if _, err := parseSMART([]byte(data), "", errors.New("exit status 2")); errors.Is(err, errSMARTStandby) == false {
			t.Fatalf("expected standby for %s, got %v", data, err)
		}
	}
}

// TestSMARTStandbyCache verifies command flags and cache behavior across active, standby, and wakeup cycles.
func TestSMARTStandbyCache(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
if [ "$#" -ne 5 ] || [ "$1" != "-n" ] || [ "$2" != standby ] || [ "$3" != "-a" ] || [ "$4" != "-j" ]; then
 echo "unsafe SMART arguments" >&2
 exit 1
fi
if [ "$SMART_TEST_MODE" = standby ]; then
 echo '{"smartctl":{"exit_status":2},"power_mode":{"name":"STANDBY"}}'
 exit 2
fi
if [ "$SMART_TEST_MODE" = denied ]; then
 echo '{"smartctl":{"exit_status":2,"messages":[{"string":"Permission denied"}]}}'
 exit 2
fi
echo '{"smartctl":{"exit_status":0},"smart_status":{"passed":true},"temperature":{"current":35},"power_on_time":{"hours":29052},"ata_smart_attributes":{"table":[{"id":4,"raw":{"value":6263}}]}}'
`
	if err := os.WriteFile(filepath.Join(dir, "smartctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SMART_TEST_MODE", "active")
	var logs bytes.Buffer
	c := NewCollector(slog.New(slog.NewTextHandler(&logs, nil)))
	now := time.Now()
	c.refreshSMART(context.Background(), now, []string{"/dev/test"})
	want := smartResult{healthKnown: true, temperature: 35, hours: 29052, cycles: 6263}
	if c.smart["/dev/test"] != want {
		t.Fatalf("active: %+v; logs: %s", c.smart, &logs)
	}
	c.smart["/dev/removed"] = want
	t.Setenv("SMART_TEST_MODE", "standby")
	c.refreshSMART(context.Background(), now.Add(time.Minute), []string{"/dev/test", "/dev/new"})
	sleeping := want
	sleeping.standby = true
	if c.smart["/dev/test"] != sleeping || c.smart["/dev/new"] != (smartResult{standby: true}) || len(c.smart) != 2 {
		t.Fatalf("standby: %+v", c.smart)
	}
	if logs.Len() != 0 {
		t.Fatalf("unexpected standby warning: %s", &logs)
	}
	t.Setenv("SMART_TEST_MODE", "denied")
	c.refreshSMART(context.Background(), now.Add(2*time.Minute), []string{"/dev/test"})
	if len(c.smart) != 0 || strings.Contains(logs.String(), "Permission denied") == false {
		t.Fatalf("permission: %+v; logs: %s", c.smart, &logs)
	}
	t.Setenv("SMART_TEST_MODE", "active")
	c.refreshSMART(context.Background(), now.Add(3*time.Minute), []string{"/dev/test"})
	if c.smart["/dev/test"] != want {
		t.Fatalf("resume: %+v", c.smart)
	}
}

// TestParseDiskPowerState verifies active, standby, and error handling for smartctl power checks.
func TestParseDiskPowerState(t *testing.T) {
	tests := []struct {
		name       string
		data       string
		stderr     string
		commandErr error
		standby    bool
		wantErr    bool
	}{
		{name: "active", data: `{"smartctl":{"exit_status":0},"power_mode":{"name":"ACTIVE"}}`, standby: false},
		{name: "idle", data: `{"smartctl":{"exit_status":0},"power_mode":{"name":"IDLE"}}`, standby: false},
		{name: "standby exit 2", data: `{"smartctl":{"exit_status":2},"power_mode":{"name":"STANDBY"}}`, commandErr: errors.New("exit status 2"), standby: true},
		{name: "standby message", data: `{"smartctl":{"exit_status":2,"messages":[{"string":"Device is in STANDBY (OS) mode, exit(2)"}]}}`, commandErr: errors.New("exit status 2"), standby: true},
		{name: "permission denied", data: `{"smartctl":{"exit_status":2,"messages":[{"string":"Permission denied"}]}}`, stderr: "Permission denied", commandErr: errors.New("exit status 2"), wantErr: true},
		{name: "empty output", data: ``, commandErr: errors.New("exit status 1"), wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseDiskPowerState([]byte(tt.data), tt.stderr, tt.commandErr)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.standby {
				t.Fatalf("standby = %v, want %v", got, tt.standby)
			}
		})
	}
}

// TestRefreshPowerStatesConcurrent verifies concurrent per-disk power checks update live snapshots without waking standby drives.
func TestRefreshPowerStatesConcurrent(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	dir := t.TempDir()
	script := `#!/bin/sh
if [ "$#" -ne 5 ] || [ "$1" != "-i" ] || [ "$2" != "-n" ] || [ "$3" != standby ] || [ "$4" != "-j" ]; then
 echo "unexpected power check arguments: $*" >&2
 exit 1
fi
sleep 0.2
case "$5" in
 /dev/sda) echo '{"smartctl":{"exit_status":2},"power_mode":{"name":"STANDBY"}}'; exit 2 ;;
 /dev/sdb) echo '{"smartctl":{"exit_status":0},"power_mode":{"name":"ACTIVE"}}'; exit 0 ;;
 *) echo '{"smartctl":{"exit_status":2,"messages":[{"string":"Permission denied"}]}}'; exit 2 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "smartctl"), []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	c := NewCollector(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	c.snapshot.Disks = []Disk{
		{Path: "/dev/sda", Standby: false},
		{Path: "/dev/sdb", Standby: true},
		{Path: "/dev/sdc", Standby: true},
	}
	start := time.Now()
	c.refreshPowerStates(context.Background(), []string{"/dev/sda", "/dev/sdb", "/dev/sdc"})
	elapsed := time.Since(start)
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("expected concurrent probes under 500ms, got %s", elapsed)
	}
	snap := c.Current()
	if !snap.Disks[0].Standby {
		t.Fatalf("/dev/sda should be standby: %+v", snap.Disks[0])
	}
	if snap.Disks[1].Standby {
		t.Fatalf("/dev/sdb should be active: %+v", snap.Disks[1])
	}
	if !snap.Disks[2].Standby {
		t.Fatalf("/dev/sdc should keep previous standby state on error: %+v", snap.Disks[2])
	}
}
