package main

import (
	"bufio"
	"encoding/hex"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)



const maxListening = 128

type sshdInfo struct {
	Installed              bool   `json:"installed"`
	ConfigReadable         bool   `json:"configReadable"`
	PasswordAuthentication string `json:"passwordAuthentication,omitempty"`
	KbdInteractive         string `json:"kbdInteractiveAuthentication,omitempty"`
	UsePAM                 string `json:"usePAM,omitempty"`
	PermitRootLogin        string `json:"permitRootLogin,omitempty"`
	PubkeyAuthentication   string `json:"pubkeyAuthentication,omitempty"`
	PermitEmptyPasswords   string `json:"permitEmptyPasswords,omitempty"`
	Ports                  []int  `json:"ports"`
	UnreadableFiles []string `json:"unreadableFiles,omitempty"`
}

type unitState struct {
	Installed bool `json:"installed"`
	Active    bool `json:"active"`
}

type firewallInfo struct {
	Ufw          unitState `json:"ufw"`
	Firewalld    unitState `json:"firewalld"`
	Nftables     unitState `json:"nftables"`
	IptablesSave bool      `json:"iptablesPersistent"`
}

type autoUpdatesInfo struct {
	Method  string `json:"method,omitempty"` 
	Enabled bool   `json:"enabled"`
	Detail  string `json:"detail,omitempty"`
}

type listenPort struct {
	Proto   string `json:"proto"` // tcp
	Address string `json:"address"`
	Port    int    `json:"port"`
}

type securitySection struct {
	Available    bool            `json:"available"`
	Error        string          `json:"error,omitempty"`
	DistroFamily string          `json:"distroFamily,omitempty"` // debian | rhel | arch | alpine | suse | other
	Systemd      bool            `json:"systemd"`
	Sshd         sshdInfo        `json:"sshd"`
	Fail2ban     unitState       `json:"fail2ban"`
	Crowdsec     unitState       `json:"crowdsec"`
	Sshguard     unitState       `json:"sshguard"`
	Firewall     firewallInfo    `json:"firewall"`
	AutoUpdates  autoUpdatesInfo `json:"autoUpdates"`
	Listening    []listenPort    `json:"listening"`
}

// ---- distro ----------------------------------------------------------------------

func distroFamily() string {
	data, err := os.ReadFile("/etc/os-release")
	if err != nil {
		return ""
	}
	vals := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			vals[k] = strings.ToLower(strings.Trim(v, `"'`))
		}
	}
	ids := " " + vals["ID"] + " " + vals["ID_LIKE"] + " "
	switch {
	case strings.Contains(ids, " debian ") || strings.Contains(ids, " ubuntu "):
		return "debian"
	case strings.Contains(ids, " rhel ") || strings.Contains(ids, " fedora ") || strings.Contains(ids, " centos "):
		return "rhel"
	case strings.Contains(ids, " arch "):
		return "arch"
	case strings.Contains(ids, " alpine "):
		return "alpine"
	case strings.Contains(ids, " suse ") || strings.Contains(ids, " opensuse "):
		return "suse"
	}
	return "other"
}

type sshdParse struct {
	settings   map[string]string
	ports      []int
	seen       map[string]bool
	unreadable []string
}

func newSshdParse() *sshdParse {
	return &sshdParse{settings: map[string]string{}, seen: map[string]bool{}}
}


func sshdFields(line string) []string {
	if i := strings.IndexAny(line, " \t="); i >= 0 && line[i] != '=' {
		rest := strings.TrimLeft(line[i:], " \t")
		if strings.HasPrefix(rest, "=") {
			line = line[:i] + " " + rest[1:]
		}
	} else if i >= 0 {
		line = line[:i] + " " + line[i+1:]
	}
	return strings.Fields(line)
}

func (p *sshdParse) file(path string, depth int) bool {
	if depth > 8 || p.seen[path] {
		return false
	}
	p.seen[path] = true
	f, err := os.Open(path)
	if err != nil {
		if !os.IsNotExist(err) {
			p.unreadable = append(p.unreadable, path)
		}
		return false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := sshdFields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.ToLower(fields[0])
		val := strings.ToLower(strings.Trim(fields[1], `"`))
		switch key {
		case "match":
			return true
		case "include":
			for _, pattern := range fields[1:] {
				if !filepath.IsAbs(pattern) {
					pattern = filepath.Join("/etc/ssh", pattern)
				}
				// Glob silently matches nothing in a directory it cannot list.
				dir := filepath.Dir(pattern)
				if _, err := os.ReadDir(dir); err != nil && !os.IsNotExist(err) {
					p.unreadable = append(p.unreadable, dir)
				}
				matches, _ := filepath.Glob(pattern)
				sort.Strings(matches)
				for _, m := range matches {
					if p.file(m, depth+1) {
						return true
					}
				}
			}
		case "port":
			if n, err := strconv.Atoi(val); err == nil {
				p.ports = append(p.ports, n)
			}
		default:
			if _, ok := p.settings[key]; !ok {
				p.settings[key] = val
			}
		}
	}
	if scanner.Err() != nil {
		p.unreadable = append(p.unreadable, path)
	}
	return false
}

func collectSshd() sshdInfo {
	info := sshdInfo{Ports: []int{}}
	for _, p := range []string{"/usr/sbin/sshd", "/usr/bin/sshd", "/sbin/sshd"} {
		if _, err := os.Stat(p); err == nil {
			info.Installed = true
			break
		}
	}
	if !info.Installed {
		return info
	}
	f, err := os.Open("/etc/ssh/sshd_config")
	if err != nil {
		return info
	}
	f.Close()
	p := newSshdParse()
	p.file("/etc/ssh/sshd_config", 0)
	settings := p.settings
	if p.ports != nil {
		info.Ports = p.ports
	}
	// Only claim the config is known when every file sshd would read was
	// read; otherwise the dashboard shows these checks as unknown.
	info.ConfigReadable = len(p.unreadable) == 0
	if len(p.unreadable) > 0 {
		info.UnreadableFiles = p.unreadable
		if len(info.UnreadableFiles) > 16 {
			info.UnreadableFiles = info.UnreadableFiles[:16]
		}
	}
	info.PasswordAuthentication = settings["passwordauthentication"]
	info.KbdInteractive = settings["kbdinteractiveauthentication"]
	if info.KbdInteractive == "" {
		info.KbdInteractive = settings["challengeresponseauthentication"] // pre-8.7 name
	}
	info.UsePAM = settings["usepam"]
	info.PermitRootLogin = settings["permitrootlogin"]
	info.PubkeyAuthentication = settings["pubkeyauthentication"]
	info.PermitEmptyPasswords = settings["permitemptypasswords"]
	if len(info.Ports) == 0 {
		info.Ports = []int{22}
	}
	return info
}


var systemctlPath string

func unitActive(unit string) bool {
	if systemctlPath == "" {
		return false
	}
	out, _, _ := runCommand(5*time.Second, systemctlPath, "is-active", unit)
	return strings.TrimSpace(out) == "active"
}

func anyExists(paths ...string) bool {
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

var aptPeriodicRe = regexp.MustCompile(`(?m)^\s*APT::Periodic::Unattended-Upgrade\s+"?(\d+)"?`)
var dnfApplyRe = regexp.MustCompile(`(?m)^\s*apply_updates\s*=\s*(\S+)`)

func collectAutoUpdates(family string) autoUpdatesInfo {
	switch family {
	case "debian":
		info := autoUpdatesInfo{Method: "unattended-upgrades"}
		if !anyExists("/usr/bin/unattended-upgrade", "/usr/bin/unattended-upgrades") {
			info.Detail = "unattended-upgrades is not installed"
			return info
		}
		files, _ := filepath.Glob("/etc/apt/apt.conf.d/*")
		sort.Strings(files)
		enabled := ""
		for _, f := range files {
			data, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			for _, m := range aptPeriodicRe.FindAllStringSubmatch(string(data), -1) {
				enabled = m[1]
			}
		}
		info.Enabled = enabled != "" && enabled != "0"
		if !info.Enabled {
			info.Detail = "installed but APT::Periodic::Unattended-Upgrade is not enabled"
		}
		return info
	case "rhel":
		if anyExists("/etc/dnf/automatic.conf") {
			info := autoUpdatesInfo{Method: "dnf-automatic"}
			if unitActive("dnf-automatic-install.timer") {
				info.Enabled = true
				return info
			}
			if unitActive("dnf-automatic.timer") {
				data, _ := os.ReadFile("/etc/dnf/automatic.conf")
				if m := dnfApplyRe.FindStringSubmatch(string(data)); m != nil && (m[1] == "yes" || m[1] == "true" || m[1] == "1") {
					info.Enabled = true
					return info
				}
				info.Detail = "dnf-automatic only downloads updates (apply_updates = no)"
				return info
			}
			info.Detail = "dnf-automatic is installed but its timer is not running"
			return info
		}
		if anyExists("/etc/yum/yum-cron.conf") {
			return autoUpdatesInfo{Method: "yum-cron", Enabled: unitActive("yum-cron")}
		}
		return autoUpdatesInfo{Method: "dnf-automatic", Detail: "dnf-automatic is not installed"}
	}
	return autoUpdatesInfo{}
}


func decodeProcAddr(s string) (net.IP, int, bool) {
	host, portHex, ok := strings.Cut(s, ":")
	if !ok {
		return nil, 0, false
	}
	port, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil {
		return nil, 0, false
	}
	raw, err := hex.DecodeString(host)
	if err != nil || (len(raw) != 4 && len(raw) != 16) {
		return nil, 0, false
	}
	ip := make(net.IP, len(raw))
	for i := 0; i < len(raw); i += 4 {
		ip[i], ip[i+1], ip[i+2], ip[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	return ip, int(port), true
}

func parseProcNet(data, proto string) []listenPort {
	var out []listenPort
	for i, line := range strings.Split(data, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 4 || f[3] != "0A" { // 0a is = to listen 
			continue
		}
		ip, port, ok := decodeProcAddr(f[1])
		if !ok || ip.IsLoopback() {
			continue
		}
		addr := ip.String()
		if ip.IsUnspecified() {
			addr = "*"
		}
		out = append(out, listenPort{Proto: proto, Address: addr, Port: port})
	}
	return out
}

func collectListening() []listenPort {
	seen := map[string]bool{}
	out := []listenPort{}
	for _, proto := range []string{"tcp", "tcp6"} {
		data, err := os.ReadFile("/proc/net/" + proto)
		if err != nil {
			continue
		}
		for _, p := range parseProcNet(string(data), proto) {
			base := strings.TrimSuffix(p.Proto, "6")
			key := base + "|" + p.Address + "|" + strconv.Itoa(p.Port)
			if seen[key] {
				continue
			}
			seen[key] = true
			p.Proto = base
			out = append(out, p)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].Proto < out[j].Proto
	})
	if len(out) > maxListening {
		out = out[:maxListening]
	}
	return out
}


var ufwEnabledRe = regexp.MustCompile(`(?m)^\s*ENABLED\s*=\s*yes`)

func collectSecurity() securitySection {
	systemctlPath, _ = exec.LookPath("systemctl")
	family := distroFamily()
	sec := securitySection{
		Available:    true,
		DistroFamily: family,
		Systemd:      systemctlPath != "",
		Sshd:         collectSshd(),
		Listening:    collectListening(),
	}
	sec.Fail2ban = unitState{Installed: anyExists("/usr/bin/fail2ban-client", "/usr/local/bin/fail2ban-client"), Active: unitActive("fail2ban")}
	sec.Crowdsec = unitState{Installed: anyExists("/usr/bin/crowdsec", "/usr/local/bin/crowdsec"), Active: unitActive("crowdsec")}
	sec.Sshguard = unitState{Installed: anyExists("/usr/sbin/sshguard", "/usr/bin/sshguard"), Active: unitActive("sshguard")}

	ufwConf, _ := os.ReadFile("/etc/ufw/ufw.conf")
	sec.Firewall.Ufw = unitState{Installed: anyExists("/usr/sbin/ufw"), Active: ufwEnabledRe.Match(ufwConf)}
	sec.Firewall.Firewalld = unitState{Installed: anyExists("/usr/sbin/firewalld"), Active: unitActive("firewalld")}
	sec.Firewall.Nftables = unitState{Installed: anyExists("/usr/sbin/nft"), Active: unitActive("nftables")}
	sec.Firewall.IptablesSave = unitActive("netfilter-persistent") || unitActive("iptables")

	sec.AutoUpdates = collectAutoUpdates(family)
	return sec
}
