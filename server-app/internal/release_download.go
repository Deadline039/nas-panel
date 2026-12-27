package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const releaseDownloadLimit = 128 << 20
const releaseExpandedLimit = 256 << 20

// releaseAsset represents a downloadable asset attached to the official GitHub Release.
type releaseAsset struct {
	Name   string `json:"name"`
	URL    string `json:"browser_download_url"`
	Size   int64  `json:"size"`
	Digest string `json:"digest"`
}

// downloadReleaseAsset enforces source URL, size, and timeout limits and verifies the GitHub SHA256 digest.
func downloadReleaseAsset(ctx context.Context, client *http.Client, release UpdateResult, name string) ([]byte, error) {
	var selected *releaseAsset
	for i := range release.Assets {
		if release.Assets[i].Name == name {
			if selected != nil {
				return nil, errors.New("duplicate release asset")
			}
			selected = &release.Assets[i]
		}
	}
	if selected == nil {
		return nil, fmt.Errorf("release asset %s not found", name)
	}
	expected := "https://github.com/Deadline039/nas-panel/releases/download/" + url.PathEscape(release.LatestVersion) + "/" + name
	if selected.URL != expected || selected.Size <= 0 || selected.Size > releaseDownloadLimit {
		return nil, errors.New("invalid release asset URL or size")
	}
	digest, err := hex.DecodeString(strings.TrimPrefix(selected.Digest, "sha256:"))
	if err != nil || len(digest) != sha256.Size || !strings.HasPrefix(selected.Digest, "sha256:") {
		return nil, errors.New("release asset has no valid SHA256 digest; upload it again to GitHub")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, selected.URL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "nas-panel-server")
	downloadClient := *client
	downloadClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		host := req.URL.Hostname()
		if len(via) >= 5 || req.URL.Scheme != "https" || (host != "github.com" && host != "release-assets.githubusercontent.com" && host != "objects.githubusercontent.com" && host != "github-releases.githubusercontent.com") {
			return errors.New("unexpected release download redirect")
		}
		return nil
	}
	response, err := downloadClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download returned HTTP %d", response.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, selected.Size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != selected.Size {
		return nil, errors.New("release download size mismatch")
	}
	sum := sha256.Sum256(data)
	if !bytes.Equal(sum[:], digest) {
		return nil, errors.New("release download SHA256 mismatch")
	}
	return data, nil
}

// releaseFirmware extracts only the APP image and rejects duplicate entries, symlinks, and oversized files.
func releaseFirmware(data []byte) ([]byte, error) {
	archive, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	var image []byte
	for _, entry := range archive.File {
		if entry.Name != "dist/app/nas-panel.bin" {
			continue
		}
		if image != nil || !entry.Mode().IsRegular() || entry.UncompressedSize64 > firmwareMaxSize {
			return nil, errors.New("invalid APP entry in firmware.zip")
		}
		reader, err := entry.Open()
		if err != nil {
			return nil, err
		}
		image, err = io.ReadAll(io.LimitReader(reader, firmwareMaxSize+1))
		reader.Close()
		if err != nil {
			return nil, err
		}
	}
	if err := validateFirmware(image); err != nil {
		return nil, err
	}
	return image, nil
}

// unpackServerRelease extracts only the server binary and web assets, rejecting traversal paths, links, and zip bombs.
func unpackServerRelease(data []byte, directory, packageName string) error {
	compressed, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer compressed.Close()
	archive := tar.NewReader(compressed)
	seen := make(map[string]bool)
	var total int64
	entries := 0
	for {
		entry, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		entries++
		total += entry.Size
		name := strings.TrimSuffix(entry.Name, "/")
		if entries > 10000 || entry.Size < 0 || total > releaseExpandedLimit || path.Clean(name) != name || strings.Contains(name, "\\") || (name != packageName && !strings.HasPrefix(name, packageName+"/")) {
			return errors.New("unsafe server archive")
		}
		if entry.Typeflag != tar.TypeReg && entry.Typeflag != tar.TypeDir {
			return errors.New("unsupported link or special file in server archive")
		}
		relative := strings.TrimPrefix(name, packageName+"/")
		if relative != "nas-panel-server" && !strings.HasPrefix(relative, "web/dist/") {
			continue
		}
		if seen[relative] {
			return errors.New("duplicate server archive entry")
		}
		seen[relative] = true
		destination := filepath.Join(directory, filepath.FromSlash(relative))
		if entry.Typeflag == tar.TypeDir {
			if err := os.MkdirAll(destination, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if relative == "nas-panel-server" {
			mode = 0o755
		}
		output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
		if err != nil {
			return err
		}
		_, copyErr := io.CopyN(output, archive, entry.Size)
		syncErr := output.Sync()
		closeErr := output.Close()
		if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
			return err
		}
	}
	for _, name := range []string{"nas-panel-server", "web/dist/index.html"} {
		info, err := os.Stat(filepath.Join(directory, name))
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("missing server package file: %s", name)
		}
	}
	return nil
}
