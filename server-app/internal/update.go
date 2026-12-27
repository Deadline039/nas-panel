package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"time"
)

const releasesURL = "https://github.com/Deadline039/nas-panel/releases"
const latestReleaseAPI = "https://api.github.com/repos/Deadline039/nas-panel/releases/latest"

// TargetUpdateResult records the comparison status for a single component (server or GD32 firmware).
type TargetUpdateResult struct {
	State          string `json:"state"`
	CurrentVersion string `json:"currentVersion"`
}

// UpdateResult represents the latest stable release check; dev builds do not infer ordering.
type UpdateResult struct {
	State          string              `json:"state"`
	CurrentVersion string              `json:"currentVersion"`
	LatestVersion  string              `json:"latestVersion,omitempty"`
	ReleaseURL     string              `json:"releaseURL"`
	Server         *TargetUpdateResult `json:"server,omitempty"`
	GD32           *TargetUpdateResult `json:"gd32,omitempty"`
	Assets         []releaseAsset      `json:"-"`
}

func (s *Server) currentGD32Version() string {
	if s.panel == nil {
		return ""
	}
	status := s.panel.Status()
	if !status.Connected {
		return ""
	}
	return status.FirmwareVersion
}

// checkUpdate checks for updates on demand independently of metric collection and HID traffic.
func (s *Server) checkUpdate(writer http.ResponseWriter, request *http.Request) {
	ctx, cancel := context.WithTimeout(request.Context(), 8*time.Second)
	defer cancel()
	serverCurrent := s.build.Version
	gd32Current := s.currentGD32Version()
	target := request.URL.Query().Get("target")
	current := serverCurrent
	switch target {
	case "", "server":
	case "gd32":
		current = gd32Current
	case "all":
	default:
		writeError(writer, http.StatusBadRequest, fmt.Errorf("unknown update target"))
		return
	}
	result, err := fetchUpdate(ctx, http.DefaultClient, latestReleaseAPI, current)
	writer.Header().Set("Cache-Control", "no-store")
	if err != nil {
		s.logger.Warn("check update", "error", err)
		writeError(writer, http.StatusBadGateway, fmt.Errorf("unable to check GitHub releases"))
		return
	}
	serverState := result.State
	gd32State := result.State
	if result.LatestVersion != "" {
		serverState = compareRelease(serverCurrent, result.LatestVersion)
		gd32State = compareRelease(gd32Current, result.LatestVersion)
	}
	result.Server = &TargetUpdateResult{State: serverState, CurrentVersion: serverCurrent}
	result.GD32 = &TargetUpdateResult{State: gd32State, CurrentVersion: gd32Current}
	if target == "all" && result.LatestVersion != "" {
		if serverState == "available" || gd32State == "available" {
			result.State = "available"
		} else if serverState == "current" && gd32State == "current" {
			result.State = "current"
		} else if serverState == "current" || gd32State == "current" {
			result.State = "current"
		} else {
			result.State = "unknown"
		}
	}
	writeJSON(writer, http.StatusOK, result)
}

// fetchUpdate queries the latest stable GitHub Release and only builds links under the fixed repository.
func fetchUpdate(ctx context.Context, client *http.Client, endpoint string, current string) (UpdateResult, error) {
	result := UpdateResult{State: "unreleased", CurrentVersion: current, ReleaseURL: releasesURL}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return result, err
	}
	request.Header.Set("Accept", "application/vnd.github+json")
	request.Header.Set("User-Agent", "nas-panel-server")
	response, err := client.Do(request)
	if err != nil {
		return result, err
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return result, nil
	}
	if response.StatusCode != http.StatusOK {
		return result, fmt.Errorf("GitHub returned HTTP %d", response.StatusCode)
	}
	var release struct {
		Tag        string         `json:"tag_name"`
		Draft      bool           `json:"draft"`
		Prerelease bool           `json:"prerelease"`
		Assets     []releaseAsset `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1024*1024)).Decode(&release); err != nil {
		return result, err
	}
	if release.Draft || release.Prerelease {
		return result, nil
	}
	if release.Tag == "" {
		return result, fmt.Errorf("invalid stable release response")
	}
	result.Assets = release.Assets
	result.LatestVersion = release.Tag
	result.ReleaseURL = releasesURL + "/tag/" + url.PathEscape(release.Tag)
	result.State = compareRelease(current, release.Tag)
	return result, nil
}

var releaseVersionPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(?:\.(0|[1-9][0-9]*))?$`)

// releaseVersion parses a strict release tag, rejecting commit hashes, prereleases, and dirty builds.
func releaseVersion(value string) ([3]uint64, bool) {
	var version [3]uint64
	parts := releaseVersionPattern.FindStringSubmatch(value)
	if parts == nil {
		return version, false
	}
	for index, part := range parts[1:] {
		if part == "" {
			continue
		}
		value, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return version, false
		}
		version[index] = value
	}
	return version, true
}

// compareRelease compares versions numerically and returns unknown when either side is unparseable.
func compareRelease(current string, latest string) string {
	installed, currentOK := releaseVersion(current)
	released, latestOK := releaseVersion(latest)
	if currentOK == false || latestOK == false {
		return "unknown"
	}
	for index := range installed {
		if released[index] > installed[index] {
			return "available"
		}
		if released[index] < installed[index] {
			return "current"
		}
	}
	return "current"
}
