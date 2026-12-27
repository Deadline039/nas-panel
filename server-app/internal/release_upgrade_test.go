package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type releaseTransport func(*http.Request) (*http.Response, error)

// RoundTrip returns in-memory responses for download tests without network access.
func (f releaseTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestDownloadReleaseAsset covers valid digests, corrupted payloads, untrusted URLs, and size limits.
func TestDownloadReleaseAsset(t *testing.T) {
	data := []byte("release package")
	sum := sha256.Sum256(data)
	asset := releaseAsset{Name: "firmware.zip", URL: "https://github.com/Deadline039/nas-panel/releases/download/v0.2/firmware.zip", Size: int64(len(data)), Digest: fmt.Sprintf("sha256:%x", sum)}
	client := &http.Client{Transport: releaseTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(data)), Header: make(http.Header)}, nil
	})}
	for _, kind := range []string{"valid", "digest", "URL", "oversize", "short", "no digest", "duplicate"} {
		t.Run(kind, func(t *testing.T) {
			candidate := asset
			switch kind {
			case "digest":
				candidate.Digest = "sha256:" + strings.Repeat("0", 64)
			case "URL":
				candidate.URL = "https://example.com/firmware.zip"
			case "oversize":
				candidate.Size = releaseDownloadLimit + 1
			case "short":
				candidate.Size++
			case "no digest":
				candidate.Digest = ""
			}
			release := UpdateResult{LatestVersion: "v0.2", Assets: []releaseAsset{candidate}}
			if kind == "duplicate" {
				release.Assets = append(release.Assets, candidate)
			}
			got, err := downloadReleaseAsset(context.Background(), client, release, "firmware.zip")
			if kind == "valid" {
				if err != nil || !bytes.Equal(got, data) {
					t.Fatalf("%s %v", got, err)
				}
			} else if err == nil {
				t.Fatal("accepted invalid asset")
			}
		})
	}
}

// makeServerArchive builds a tar.gz package for safe unpacking and rollback tests.
func makeServerArchive(t *testing.T, names map[string]string, special byte) []byte {
	t.Helper()
	var output bytes.Buffer
	compressed := gzip.NewWriter(&output)
	archive := tar.NewWriter(compressed)
	for name, body := range names {
		kind := byte(tar.TypeReg)
		if special != 0 {
			kind = special
			body = ""
		}
		if err := archive.WriteHeader(&tar.Header{Name: name, Mode: 0755, Size: int64(len(body)), Typeflag: kind, Linkname: "/tmp/unsafe"}); err != nil {
			t.Fatal(err)
		}
		if _, err := archive.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}

// TestServerArchiveRejectsUnsafeEntries verifies path traversal and links cannot escape the staging directory.
func TestServerArchiveRejectsUnsafeEntries(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind byte
	}{{"pkg/../outside", 0}, {"/absolute", 0}, {"pkg/web/dist/link", tar.TypeSymlink}, {"pkg/nas-panel-server", tar.TypeLink}} {
		data := makeServerArchive(t, map[string]string{tc.name: "bad"}, tc.kind)
		if err := unpackServerRelease(data, t.TempDir(), "pkg"); err == nil {
			t.Fatalf("accepted %s", tc.name)
		}
	}
	dir := t.TempDir()
	data := makeServerArchive(t, map[string]string{"pkg/nas-panel-server": "executable", "pkg/web/dist/index.html": "page", "pkg/config.example.json": "ignored"}, 0)
	if err := unpackServerRelease(data, dir, "pkg"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.example.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("extracted config")
	}
}

// TestReleaseFirmwareSelectsAPP confirms only the APP image is extracted and never the bootloader.
func TestReleaseFirmwareSelectsAPP(t *testing.T) {
	image := testFirmware()
	var data bytes.Buffer
	archive := zip.NewWriter(&data)
	for name, body := range map[string][]byte{"dist/app/nas-panel.bin": image, "dist/bootloader/nas-panel-bootloader.bin": []byte("not APP")} {
		entry, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	archive.Close()
	got, err := releaseFirmware(data.Bytes())
	if err != nil || !bytes.Equal(got, image) {
		t.Fatalf("APP selection: %v", err)
	}
}

// TestServerSwapRollback confirms partial and startup failures restore the binary and web UI while keeping config.
func TestServerSwapRollback(t *testing.T) {
	for _, partial := range []bool{false, true} {
		root := t.TempDir()
		stage, err := os.MkdirTemp(root, ".nas-panel-update-")
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{"nas-panel-server": "old exe", "web/dist/index.html": "old web", "config.json": "config"}
		for name, body := range files {
			p := filepath.Join(root, name)
			os.MkdirAll(filepath.Dir(p), 0755)
			os.WriteFile(p, []byte(body), 0644)
		}
		os.MkdirAll(filepath.Join(stage, "new", "web", "dist"), 0755)
		os.WriteFile(filepath.Join(stage, "new", "nas-panel-server"), []byte("new exe"), 0755)
		os.WriteFile(filepath.Join(stage, "new", "web", "dist", "index.html"), []byte("new web"), 0644)
		if partial {
			os.RemoveAll(filepath.Join(stage, "new", "web"))
		}
		plan := &serverInstall{Root: root, Stage: stage, Version: "v0.2"}
		err = plan.swap()
		if (err != nil) != partial {
			t.Fatalf("swap %v: %v", partial, err)
		}
		if err := plan.rollback(errors.New("startup failed")); err != nil {
			t.Fatal(err)
		}
		for name, body := range files {
			got, err := os.ReadFile(filepath.Join(root, name))
			if err != nil || string(got) != body {
				t.Fatalf("restore %s: %s %v", name, got, err)
			}
		}
	}
}

// TestUpgradeAPIGuards verifies cross-site requests, invalid targets, and concurrent upgrades are rejected.
func TestUpgradeAPIGuards(t *testing.T) {
	server := NewServer(&Store{cfg: Default()}, nil, nil, nil, BuildInfo{Version: "v0.1"}, t.TempDir(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer server.upgrades.Close()
	defer server.firmware.Close()
	for _, tc := range []struct {
		body, origin string
		code         int
	}{
		{`{"target":"server","version":"v0.2"}`, "https://evil.invalid", 403},
		{`{"target":"invalid","version":"v0.2"}`, "", 400},
		{`{"target":"gd32","version":"not-a-tag"}`, "", 400},
		{`{"target":"all","version":"v0.2"}`, "", 400},
	} {
		request := httptest.NewRequest("POST", "http://nas.local/api/v1/update", strings.NewReader(tc.body))
		request.Header.Set("Origin", tc.origin)
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, request)
		if recorder.Code != tc.code {
			t.Fatalf("%s: %d %s", tc.body, recorder.Code, recorder.Body.String())
		}
	}
	server.upgrades.state.Busy = true
	if !errors.Is(server.upgrades.StartLocalFirmware("app.bin", nil), errFirmwareBusy) {
		t.Fatal("allowed local flash during release update")
	}
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest("POST", "/api/v1/update", strings.NewReader(`{"target":"gd32","version":"v0.2"}`)))
	if recorder.Code != 409 {
		t.Fatal(recorder.Code)
	}
	var state ReleaseUpgradeStatus
	raw, _ := json.Marshal(server.upgrades.Status())
	if json.Unmarshal(raw, &state) != nil || !state.Busy {
		t.Fatal("invalid status")
	}
}
