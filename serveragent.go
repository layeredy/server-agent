// Layeredy server monitoring agent.
// Collects host statistics and reports them to Layeredy.
// lyrdy.co/serveragent | lyrdy.co/server-agent-error | lyrdy.co/support
//
// Configuration:
//   LAYEREDY_TOKEN    (required)  Per-install token from the dashboard.
//   LAYEREDY_URL      (optional)  Base URL of the platform. Default: https://app.layeredy.com | Generally, you do not need to change this unless you have a Layeredy Enterprise instance.
//                                 Always used over HTTPS: an http:// URL is upgraded to https://.
//   LAYEREDY_INTERVAL (optional)  Metrics report interval in seconds. Default/min: 5, max: 3600.
//   LAYEREDY_AUTO_UPDATE (optional) Check for and install agent updates. Default: false.
//   LAYEREDY_CONTAINERS (optional) Report Docker/Podman containers. Default: true.
//   LAYEREDY_SERVICES   (optional) Report systemd services. Default: true.
//   LAYEREDY_PACKAGES   (optional) Report pending package updates. Default: true.
//   LAYEREDY_HARDWARE   (optional) Report temperatures, GPUs and network interfaces. Default: true.
//   LAYEREDY_STORAGE    (optional) Report filesystems, disks, SMART and RAID health. Default: true.
//   LAYEREDY_SECURITY   (optional) Report SSH / firewall / fail2ban / auto-update settings
//                                  and publicly listening ports. Default: true.
//   LAYEREDY_SMART_DIR  (optional) Where the root SMART timer writes smartctl output.
//                                  Default: /var/lib/layeredy-server-agent/smart
//   LAYEREDY_DOCKER_SOCKET (optional) Container runtime socket. Default: auto-detect.
//
// NOTICE: Make sure to whitelist app.layeredy.com in your firewall if you have one, so the agent can report metrics to the Layeredy platform.
//
// Server agent is source-available at https://github.com/layeredy/server-agent
// Features built into server-agent require a paid Layeredy plan. See https://layeredy.com/pricing for details.
// For support, visit https://lyrdy.co/support/
// Built for Layeredy Uptime (layeredy.com/uptime)

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const AgentVersion = "1.2.5"

const (
	defaultIntervalSeconds = 5
	minIntervalSeconds     = 5
	maxIntervalSeconds     = 3600
)

var (
	token        string
	baseURL      string
	ingestURL    string
	inventoryURL string
)

func loadDotEnv() {
	envPath := os.Getenv("LAYEREDY_ENV_FILE")
	if envPath == "" {
		exePath, err := os.Executable()
		if err == nil {
			if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
				exePath = resolved
			}
			envPath = filepath.Join(filepath.Dir(exePath), ".env")
		}
	}
	if envPath == "" {
		return
	}
	data, err := os.ReadFile(envPath)
	if err != nil {
		return
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		eq := strings.Index(line, "=")
		if eq == -1 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		value := strings.TrimSpace(line[eq+1:])
		if len(value) >= 2 {
			if (strings.HasPrefix(value, `"`) && strings.HasSuffix(value, `"`)) ||
				(strings.HasPrefix(value, "'") && strings.HasSuffix(value, "'")) {
				value = value[1 : len(value)-1]
			}
		}
		os.Setenv(key, value)
	}
}

func log(msg string) {
	fmt.Printf("[layeredy-server-agent] %s %s\n", time.Now().UTC().Format(time.RFC3339), msg)
}


var httpClient = &http.Client{
	Timeout: 15 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func normalizeBaseURL(raw string, allowHTTP bool) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("invalid LAYEREDY_URL %q: %v", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
	case "http":
		if allowHTTP {
			u.Scheme = "http"
		} else {
			u.Scheme = "https"
		}
	default:
		return "", fmt.Errorf("invalid LAYEREDY_URL %q: scheme must be https", raw)
	}
	if u.Host == "" {
		return "", fmt.Errorf("invalid LAYEREDY_URL %q: missing host", raw)
	}
	u.User = nil
	u.RawQuery, u.Fragment = "", ""
	return strings.TrimRight(u.String(), "/"), nil
}


func devHTTPAllowed() bool {
	return devHTTPBuild && envEnabled("LAYEREDY_DEV_ALLOW_HTTP", false)
}

func postJSON(url string, payload interface{}) (int, []byte, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, nil, err
	}

	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", fmt.Sprintf("layeredy-server-agent/%s (lyrdy.co/server-agent)", AgentVersion))

	resp, err := httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, respBody, nil
}

func snippet(b []byte) string {
	s := string(b)
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

type ingestResponse struct {
	NextReportSeconds int `json:"nextReportSeconds"`
}

func reportOnce(collector *metricsCollector) int {
	payload := collector.collect()
	status, respBody, err := postJSON(ingestURL, payload)
	if err != nil {
		log(fmt.Sprintf("report failed: %s (lyrdy.co/server-agent-error)", err.Error()))
		return 0
	}
	switch status {
	case 200:
		if !reportedOK {
			log("reported OK (200) | lyrdy.co/serveragent")
			reportedOK = true
		}
		var r ingestResponse
		_ = json.Unmarshal(respBody, &r)
		return r.NextReportSeconds
	case 403:
		log("ERROR 403: invalid token. Check LAYEREDY_TOKEN. Exiting. (lyrdy.co/server-agent-error)")
		os.Exit(1)
	case 429:
		log("rate limited (429) — reporting too frequently. Will retry next cycle. (lyrdy.co/server-agent-error)")
	default:
		log(fmt.Sprintf("unexpected response %d: %s", status, snippet(respBody)))
	}
	reportedOK = false
	return 0
}

// reportedOK suppresses the per-report success line (which at 5s would flood
// the journal); it is logged once, then again after any failure recovers.
var reportedOK bool

func clampInterval(v int) int {
	if v < minIntervalSeconds {
		return minIntervalSeconds
	}
	if v > maxIntervalSeconds {
		return maxIntervalSeconds
	}
	return v
}

// envEnabled reads an on/off flag; anything other than an explicit "off"
// value keeps the default.
func envEnabled(key string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "0", "false", "no", "off", "disabled":
		return false
	case "1", "true", "yes", "on", "enabled":
		return true
	}
	return def
}

const banner = `
 _               _                     __                                                 _
| |             | |                   / /                                                | |
| |_   _ _ __ __| |_   _   ___ ___   / /__  ___ _ ____   _____ _ __ __ _  __ _  ___ _ __ | |_
| | | | | '__/ _` + "`" + ` | | | | / __/ _ \ / / __|/ _ \ '__\ \ / / _ \ '__/ _` + "`" + ` |/ _` + "`" + ` |/ _ \ '_ \| __|
| | |_| | | | (_| | |_| || (_| (_) / /\__ \  __/ |   \ V /  __/ | | (_| | (_| |  __/ | | | |_
|_|\__, |_|  \__,_|\__, (_)___\___/_/ |___/\___|_|    \_/ \___|_|  \__,_|\__, |\___|_| |_|\__|
    __/ |           __/ |                                                 __/ |
   |___/           |___/                                                 |___/
`

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--update" {
		version, err := updateAgent(newUpdateClient(), AgentVersion)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		if version != AgentVersion {
			fmt.Println(version)
		}
		return
	}
	loadDotEnv()

	token = os.Getenv("LAYEREDY_TOKEN")
	rawURL := getEnvDefault("LAYEREDY_URL", "https://app.layeredy.com")
	var err error
	allowHTTP := devHTTPAllowed()
	if baseURL, err = normalizeBaseURL(rawURL, allowHTTP); err != nil {
		fmt.Fprintln(os.Stderr, "[layeredy-server-agent] "+err.Error())
		os.Exit(1)
	}
	if strings.HasPrefix(strings.ToLower(baseURL), "http://") {
		fmt.Fprintf(os.Stderr, "[layeredy-server-agent] WARNING: DEV BUILD reporting over plain http to %s; the token is sent unencrypted. Never use this build in production.\n", baseURL)
	} else if strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "http://") {
		fmt.Fprintf(os.Stderr, "[layeredy-server-agent] LAYEREDY_URL uses http://; the agent only reports over HTTPS, using %s\n", baseURL)
	}
	userInterval := defaultIntervalSeconds
	if v, err := strconv.Atoi(strings.TrimSpace(os.Getenv("LAYEREDY_INTERVAL"))); err == nil {
		userInterval = clampInterval(v)
	}

	if token == "" {
		fmt.Fprintln(os.Stderr, "[layeredy-server-agent] LAYEREDY_TOKEN is required. Get one from the dashboard (Servers -> Add Server). See https://lyrdy.co/serveragent")
		os.Exit(1)
	}

	ingestURL = baseURL + "/api/servers/ingest"
	inventoryURL = baseURL + "/api/servers/inventory"

	invCfg := inventoryConfig{
		containers: envEnabled("LAYEREDY_CONTAINERS", true),
		services:   envEnabled("LAYEREDY_SERVICES", true),
		packages:   envEnabled("LAYEREDY_PACKAGES", true),
		hardware:   envEnabled("LAYEREDY_HARDWARE", true),
		storage:    envEnabled("LAYEREDY_STORAGE", true),
		security:   envEnabled("LAYEREDY_SECURITY", true),
	}
	if invCfg.hardware {
		invCfg.gpus = &gpuCollector{}
		invCfg.gpus.get() 
	}

	fmt.Print(banner + "\n")
	fmt.Printf("Starting Layeredy Server Uptime Agent (v%s)...\n", AgentVersion)
	log(fmt.Sprintf("reporting every %ds (containers=%t services=%t packages=%t hardware=%t storage=%t security=%t)", userInterval, invCfg.containers, invCfg.services, invCfg.packages, invCfg.hardware, invCfg.storage, invCfg.security))

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	stopCh := make(chan struct{})
	go func() {
		<-sigCh
		log("shutting down")
		close(stopCh)
	}()

	go runInventory(stopCh, invCfg)
	if envEnabled("LAYEREDY_AUTO_UPDATE", false) && !envEnabled("LAYEREDY_UPDATE_MANAGED", false) {
		go runAutoUpdater(stopCh)
	}

	collector := newMetricsCollector(invCfg.gpus)
	interval := userInterval
	for {
		started := time.Now()
		if next := reportOnce(collector); next > 0 {
			interval = clampInterval(next)
			if interval < userInterval {
				interval = userInterval
			}
		}
		wait := time.Duration(interval)*time.Second - time.Since(started)
		if wait < time.Second {
			wait = time.Second
		}
		select {
		case <-time.After(wait):
		case <-stopCh:
			return
		}
	}
}

func getEnvDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// Found a bug? Report it via Github Issues or https://lyrdy.co/support
// Usage and distribution is governed under the Layeredy Terms of Service (https://layeredy.com/terms).
