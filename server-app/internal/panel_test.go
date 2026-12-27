package main

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"testing"
	"time"
)

type fakeHIDDevice struct {
	readCalls  int
	writeCalls int
	cancel     context.CancelFunc
	request    [FrameSize]byte
}

func (d *fakeHIDDevice) ReadWithTimeout(p []byte, _ time.Duration) (int, error) {
	d.readCalls++
	switch d.readCalls {
	case 1:
		return -1, errors.New("Interrupted system call")
	case 2:
		copy(p, d.request[:])
		return FrameSize, nil
	default:
		d.cancel()
		return -1, errors.New("Interrupted system call")
	}
}

func (d *fakeHIDDevice) Write(p []byte) (int, error) {
	d.writeCalls++
	if d.writeCalls == 1 {
		return -1, errors.New("Interrupted system call")
	}
	return len(p), nil
}

func buildTestRequestFrame(sequence uint32) [FrameSize]byte {
	var frame [FrameSize]byte
	frame[0] = Version
	frame[1] = FrameRequest
	binary.LittleEndian.PutUint32(frame[3:7], sequence)
	binary.LittleEndian.PutUint16(frame[7:9], RequestSize)
	payload := frame[10 : 10+RequestSize]
	payload[0] = PageOverview
	binary.LittleEndian.PutUint32(payload[1:5], math.Float32bits(12.0))
	binary.LittleEndian.PutUint32(payload[5:9], math.Float32bits(2.5))
	payload[9] = 40
	payload[10] = 50
	payload[11] = 0
	frame[9] = CRC8(payload)
	return frame
}

func TestServeRetriesInterruptedHIDCalls(t *testing.T) {
	dir := t.TempDir()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store, err := Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	energy, err := NewEnergyMeter(filepath.Join(dir, "energy.json"), logger)
	if err != nil {
		t.Fatal(err)
	}
	collector := NewCollector(logger)
	service := NewService(store, collector, energy, BuildInfo{Version: "v0.2", Commit: "deadbeef"}, logger)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	device := &fakeHIDDevice{
		cancel:  cancel,
		request: buildTestRequestFrame(7),
	}

	err = service.serve(ctx, device)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("serve returned unexpected error: %v", err)
	}
	if device.writeCalls != 2 {
		t.Fatalf("writeCalls = %d, want 2 (1 interrupted + 1 retry)", device.writeCalls)
	}
	status := service.Status()
	if status.Responses != 1 {
		t.Fatalf("Responses = %d, want 1", status.Responses)
	}
	if status.LastError != "" {
		t.Fatalf("LastError = %q, want empty", status.LastError)
	}
}
