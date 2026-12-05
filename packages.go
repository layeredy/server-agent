package main

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"
)


const (
	maxPackages          = 5000
	packagesMaxStaleness = 6 * time.Hour
)

type packageUpdate struct {
	Name      string `json:"name"`
	Current   string `json:"current"`
	Available string `json:"available"`
	Origin    string `json:"origin,omitempty"`
	Security  bool   `json:"security"`
}

type packagesSection struct {
	Available      bool            `json:"available"`
	Manager        string          `json:"manager,omitempty"`
	RebootRequired bool            `json:"rebootRequired"`
	Error          string          `json:"error,omitempty"`
	Items          []packageUpdate `json:"items"`
}

func detectPackageManager() string {
	if runtime.GOOS != "linux" {
		return ""
	}
	for _, m := range []string{"apt", "dnf", "yum", "pacman", "apk"} {
		if _, err := exec.LookPath(m); err == nil {
			return m
		}
	}
	return ""
}

var packageWatchPaths = map[string][]string{
	"apt":    {"/var/lib/dpkg/status", "/var/lib/apt/lists"},
	"dnf":    {"/var/lib/rpm", "/var/lib/rpm/rpmdb.sqlite", "/var/cache/dnf", "/var/cache/libdnf5"},
	"yum":    {"/var/lib/rpm", "/var/lib/rpm/Packages", "/var/cache/yum"},
	"pacman": {"/var/lib/pacman/local", "/var/lib/pacman/sync"},
	"apk":    {"/lib/apk/db/installed", "/var/cache/apk"},
}

type packageWatcher struct {
	manager    string
	lastSig    string
	pendingSig string
	lastCheck  time.Time
}

func (w *packageWatcher) signature() string {
	var b strings.Builder
	for _, p := range packageWatchPaths[w.manager] {
		if fi, err := os.Stat(p); err == nil {
			fmt.Fprintf(&b, "%s:%d;", p, fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

func (w *packageWatcher) due() bool {
	w.pendingSig = w.signature()
	if w.lastCheck.IsZero() || time.Since(w.lastCheck) >= packagesMaxStaleness {
		return true
	}
	return w.pendingSig != w.lastSig
}

func (w *packageWatcher) markDone() {
	w.lastSig = w.pendingSig
	w.lastCheck = time.Now()
}

var aptLineRe = regexp.MustCompile(`^([^/\s]+)/(\S+)\s+(\S+)\s+\S+\s+\[upgradable from: ([^\]]+)\]`)

func parseAptUpgradable(out string) []packageUpdate {
	var items []packageUpdate
	for _, line := range strings.Split(out, "\n") {
		m := aptLineRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		items = append(items, packageUpdate{
			Name:      m[1],
			Origin:    m[2],
			Available: m[3],
			Current:   strings.TrimSpace(m[4]),
			Security:  strings.Contains(m[2], "-security"),
		})
	}
	return items
}

type rpmUpdate struct {
	nameArch string
	version  string
	repo     string
}

func parseDnfCheckUpdate(out string) []rpmUpdate {
	var items []rpmUpdate
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Obsoleting Packages") || strings.HasPrefix(trimmed, "Security:") {
			break
		}
		fields := strings.Fields(trimmed)
		if len(fields) != 3 || !strings.Contains(fields[0], ".") {
			continue
		}
		items = append(items, rpmUpdate{nameArch: fields[0], version: fields[1], repo: fields[2]})
	}
	return items
}

func splitNameArch(nameArch string) (string, string) {
	if i := strings.LastIndexByte(nameArch, '.'); i > 0 {
		return nameArch[:i], nameArch[i+1:]
	}
	return nameArch, ""
}

func parseDnfSecurityList(out string) map[string]bool {
	set := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 3 && strings.Contains(strings.ToLower(fields[1]), "sec") {
			set[fields[len(fields)-1]] = true
		}
	}
	return set
}

func stripEpoch(v string) string {
	if i := strings.IndexByte(v, ':'); i >= 0 {
		return v[i+1:]
	}
	return v
}

func collectRpmUpdates(manager string) ([]packageUpdate, error) {
	out, code, err := runCommand(2*time.Minute, manager, "-q", "-C", "check-update")
	if err != nil && code != 100 { // 100 means that something is available
		return nil, err
	}
	updates := parseDnfCheckUpdate(out)
	if len(updates) == 0 {
		return nil, nil
	}

	secOut, _, _ := runCommand(2*time.Minute, manager, "-q", "-C", "updateinfo", "list", "--security")
	security := parseDnfSecurityList(secOut)

	names := make([]string, 0, len(updates))
	for _, u := range updates {
		n, _ := splitNameArch(u.nameArch)
		names = append(names, n)
	}
	current := map[string]string{}
	args := append([]string{"-q", "--qf", "%{NAME}.%{ARCH} %|EPOCH?{%{EPOCH}:}:{}|%{VERSION}-%{RELEASE}\n"}, names...)
	if rpmOut, _, _ := runCommand(30*time.Second, "rpm", args...); rpmOut != "" {
		for _, line := range strings.Split(rpmOut, "\n") {
			if f := strings.Fields(line); len(f) == 2 {
				current[f[0]] = f[1]
			}
		}
	}

	items := make([]packageUpdate, 0, len(updates))
	for _, u := range updates {
		name, arch := splitNameArch(u.nameArch)
		nevra := name + "-" + stripEpoch(u.version) + "." + arch
		nevraEpoch := name + "-" + u.version + "." + arch
		items = append(items, packageUpdate{
			Name:      name,
			Current:   current[u.nameArch],
			Available: u.version,
			Origin:    u.repo,
			Security:  security[nevra] || security[nevraEpoch],
		})
	}
	return items, nil
}

func parsePacmanQu(out string) []packageUpdate {
	var items []packageUpdate
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[2] != "->" {
			continue
		}
		items = append(items, packageUpdate{Name: f[0], Current: f[1], Available: f[3]})
	}
	return items
}

var apkNameVersionRe = regexp.MustCompile(`^(.+)-(\d[^-]*-r\d+)$`)

func splitApkNameVersion(s string) (string, string) {
	if m := apkNameVersionRe.FindStringSubmatch(s); m != nil {
		return m[1], m[2]
	}
	return s, ""
}

var apkUpgradableRe = regexp.MustCompile(`\[upgradable from: ([^\]]+)\]`)

func parseApkUpgradable(out string) []packageUpdate {
	var items []packageUpdate
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		m := apkUpgradableRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name, available := splitApkNameVersion(f[0])
		_, current := splitApkNameVersion(strings.TrimSpace(m[1]))
		items = append(items, packageUpdate{Name: name, Current: current, Available: available})
	}
	return items
}

func rebootRequired() bool {
	_, err := os.Stat("/var/run/reboot-required")
	return err == nil
}

func collectPackages(manager string) packagesSection {
	if manager == "" {
		return packagesSection{Available: false, Error: "no supported package manager found (apt, dnf, yum, pacman, apk)"}
	}
	var (
		items []packageUpdate
		err   error
		out   string
	)
	switch manager {
	case "apt":
		out, _, err = runCommand(2*time.Minute, "apt", "list", "--upgradable")
		items = parseAptUpgradable(out)
	case "dnf", "yum":
		items, err = collectRpmUpdates(manager)
	case "pacman":
		var code int
		out, code, err = runCommand(time.Minute, "pacman", "-Qu")
		if code == 1 && strings.TrimSpace(out) == "" {
			err = nil // nothing to report if 0
		}
		items = parsePacmanQu(out)
	case "apk":
		out, _, err = runCommand(time.Minute, "apk", "list", "-u")
		items = parseApkUpgradable(out)
	}

	sec := packagesSection{Available: true, Manager: manager, RebootRequired: rebootRequired()}
	if err != nil && len(items) == 0 {
		msg := err.Error()
		if len(msg) > 300 {
			msg = msg[:300]
		}
		sec.Available, sec.Error = false, msg
		return sec
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name < items[j].Name })
	if len(items) > maxPackages {
		items = items[:maxPackages]
	}
	if items == nil {
		items = []packageUpdate{}
	}
	sec.Items = items
	return sec
}
