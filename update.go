package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	latestReleaseURL = "https://api.github.com/repos/layeredy/server-agent/releases/latest"
	releaseDownload  = "https://github.com/layeredy/server-agent/releases/download/"
	integrityURL     = "https://integrity.layeredy.com/server-agent/"
	maxUpdateSize    = 128 << 20
)

var releaseVersion = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func parseReleaseVersion(version string) ([]uint64, error) {
	parts := releaseVersion.FindStringSubmatch(version)
	if parts == nil {
		return nil, fmt.Errorf("invalid stable version %q", version)
	}
	numbers := make([]uint64, 3)
	for i, part := range parts[1:] {
		number, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return nil, err
		}
		numbers[i] = number
	}
	return numbers, nil
}

func newUpdateClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Minute,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			host := req.URL.Host
			if len(via) >= 10 || req.URL.Scheme != "https" ||
				via[0].URL.Host != "github.com" ||
				(host != "github.com" && host != "release-assets.githubusercontent.com" && host != "objects.githubusercontent.com") {
				return fmt.Errorf("unexpected update redirect to %s", host)
			}
			return nil
		},
	}
}

func runAutoUpdater(stop <-chan struct{}) {
	client := newUpdateClient()
	timer := time.NewTicker(24 * time.Hour)
	defer timer.Stop()

	installed := AgentVersion
	for {
		version, err := updateAgent(client, installed)
		if err != nil {
			log("automatic update: " + err.Error())
		} else if version != installed {
			installed = version
			log("installed agent v" + version + "; it will run on the next restart")
		}
		select {
		case <-stop:
			return
		case <-timer.C:
		}
	}
}

func openUpdateURL(client *http.Client, address string) (io.ReadCloser, error) {
	resp, err := client.Get(address)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("%s returned HTTP %d", address, resp.StatusCode)
	}
	return resp.Body, nil
}

func readUpdateDocument(client *http.Client, address string) ([]byte, error) {
	body, err := openUpdateURL(client, address)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(body, limit+1))
	if len(data) > limit {
		return nil, fmt.Errorf("update metadata exceeds size limit")
	}
	return data, err
}

func updateAgent(client *http.Client, installed string) (string, error) {
	current, err := parseReleaseVersion(installed)
	if err != nil {
		return installed, err
	}
	data, err := readUpdateDocument(client, latestReleaseURL)
	if err != nil {
		return installed, err
	}
	var release struct {
		Tag        string `json:"tag_name"`
		Draft      bool   `json:"draft"`
		Prerelease bool   `json:"prerelease"`
	}
	if err := json.Unmarshal(data, &release); err != nil {
		return installed, err
	}
	if release.Draft || release.Prerelease {
		return installed, nil
	}
	version := strings.TrimPrefix(release.Tag, "v")
	candidate, err := parseReleaseVersion(version)
	if err != nil {
		return installed, err
	}
	if slices.Compare(candidate, current) <= 0 {
		return installed, nil
	}

	name := "layeredy-server-agent-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	manifest, err := readUpdateDocument(client, integrityURL+version+"/SHA256SUMS")
	if err != nil {
		return installed, err
	}
	expected, err := expectedDigest(manifest, name)
	if err != nil {
		return installed, err
	}

	executable, err := os.Executable()
	if err != nil {
		return installed, err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return installed, err
	}
	if err := installUpdate(client, releaseDownload+release.Tag+"/"+name, executable, expected); err != nil {
		return installed, err
	}
	return version, nil
}

func expectedDigest(manifest []byte, name string) ([]byte, error) {
	var digest []byte
	for _, line := range strings.Split(string(manifest), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		if digest != nil {
			return nil, fmt.Errorf("duplicate SHA-256 entry for %s", name)
		}
		sum, err := hex.DecodeString(fields[0])
		if err != nil || len(sum) != sha256.Size {
			return nil, fmt.Errorf("invalid SHA-256 entry for %s", name)
		}
		digest = sum
	}
	if digest == nil {
		return nil, fmt.Errorf("missing SHA-256 entry for %s", name)
	}
	return digest, nil
}

func installUpdate(client *http.Client, address, executable string, expected []byte) error {
	info, err := os.Stat(executable)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("agent executable is not a regular file")
	}
	body, err := openUpdateURL(client, address)
	if err != nil {
		return err
	}
	defer body.Close()

	file, err := os.CreateTemp(filepath.Dir(executable), ".layeredy-update-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()

	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(body, maxUpdateSize+1))
	if err != nil {
		return err
	}
	if size == 0 || size > maxUpdateSize || !bytes.Equal(hash.Sum(nil), expected) {
		return fmt.Errorf("downloaded agent failed size or SHA-256 verification")
	}
	if err := prepareUpdate(file, info); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}

	current, err := os.Lstat(executable)
	if err != nil {
		return err
	}
	if !os.SameFile(info, current) {
		return fmt.Errorf("agent executable changed during download")
	}
	return replaceAgent(file.Name(), executable)
}
