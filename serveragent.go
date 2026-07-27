// Layeredy server monitoring agent.
// Collects host statistics and reports them to Layeredy.
// lyrdy.co/serveragent | lyrdy.co/server-agent-error | lyrdy.co/support
//
// Configuration:
//   LAYEREDY_TOKEN    (required)  Per-install token from the dashboard.
//   LAYEREDY_URL      (optional)  Base URL of the platform. Default: https://app.layeredy.com | Generally, you do not need to change this unless you have a Layeredy Enterprise instance.
//   LAYEREDY_INTERVAL (optional)  Report interval in seconds. Default/API min: 60. 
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
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const AgentVersion = "1.0.0"

var (
	token           string
	baseURL         string
	intervalSeconds int
	ingestURL       string
)

// ---- env loader ------------------------------------------------------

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

// ---- Metric collection -----------------------------------------------

type cpuTimes struct {
	idle  uint64
	total uint64
}

func readCpuTimes() (cpuTimes, error) {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return cpuTimes{}, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "cpu ") {
			continue
		}
		fields := strings.Fields(line)[1:]
		var total uint64
		var idle uint64
		for i, field := range fields {
			v, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				continue
			}
			total += v
			// fields order: user nice system idle iowait irq softirq steal guest guest_nice
			if i == 3 {
				idle = v
			}
		}
		return cpuTimes{idle: idle, total: total}, nil
	}
	return cpuTimes{}, fmt.Errorf("cpu line not found")
}

func measureCpuUsage(sample time.Duration) *float64 {
	start, err := readCpuTimes()
	if err != nil {
		return nil
	}
	time.Sleep(sample)
	end, err := readCpuTimes()
	if err != nil {
		return nil
	}
	idleDiff := float64(end.idle - start.idle)
	totalDiff := float64(end.total - start.total)
	if totalDiff <= 0 {
		return nil
	}
	usage := (1 - idleDiff/totalDiff) * 100
	if usage < 0 {
		usage = 0
	}
	if usage > 100 {
		usage = 100
	}
	return &usage
}

type diskInfo struct {
	used  *int64
	total *int64
}

func measureDisk() diskInfo {
	if runtime.GOOS == "windows" {
		return diskInfo{}
	}
	cmd := exec.Command("df", "-k", "-P", "/")
	var out bytes.Buffer
	cmd.Stdout = &out
	done := make(chan error, 1)
	if err := cmd.Start(); err != nil {
		return diskInfo{}
	}
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return diskInfo{}
		}
	case <-time.After(5 * time.Second):
		cmd.Process.Kill()
		return diskInfo{}
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 2 {
		return diskInfo{}
	}
	parts := strings.Fields(lines[len(lines)-1])
	if len(parts) < 3 {
		return diskInfo{}
	}
	totalKb, err1 := strconv.ParseInt(parts[1], 10, 64)
	usedKb, err2 := strconv.ParseInt(parts[2], 10, 64)
	if err1 != nil || err2 != nil {
		return diskInfo{}
	}
	total := totalKb * 1024
	used := usedKb * 1024
	return diskInfo{used: &used, total: &total}
}

var osReleaseNameRe = regexp.MustCompile(`(?m)^PRETTY_NAME="?([^"\n]+)"?`)

func detectOs() string {
	switch runtime.GOOS {
	case "linux":
		if data, err := os.ReadFile("/etc/os-release"); err == nil {
			if m := osReleaseNameRe.FindStringSubmatch(string(data)); m != nil {
				return m[1]
			}
		}
		return fmt.Sprintf("Linux %s", kernelRelease())
	case "darwin":
		return fmt.Sprintf("macOS %s", kernelRelease())
	case "windows":
		return fmt.Sprintf("Windows %s", kernelRelease())
	default:
		return fmt.Sprintf("%s %s", runtime.GOOS, kernelRelease())
	}
}

func kernelRelease() string {
	if runtime.GOOS == "windows" {
		return ""
	}
	out, err := exec.Command("uname", "-r").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func cpuModel() string {
	f, err := os.Open("/proc/cpuinfo")
	if err != nil {
		return ""
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "model name") {
			parts := strings.SplitN(line, ":", 2)
			if len(parts) == 2 {
				return strings.TrimSpace(parts[1])
			}
		}
	}
	return ""
}

func cpuCores() int {
	return runtime.NumCPU()
}

type memInfo struct {
	totalBytes uint64
	freeBytes  uint64
}

var memInfoRe = regexp.MustCompile(`(\w+):\s+(\d+)\s*kB`)

func readMemInfo() memInfo {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return memInfo{}
	}
	values := map[string]uint64{}
	for _, m := range memInfoRe.FindAllStringSubmatch(string(data), -1) {
		v, err := strconv.ParseUint(m[2], 10, 64)
		if err != nil {
			continue
		}
		values[m[1]] = v * 1024
	}
	total := values["MemTotal"]
	available, ok := values["MemAvailable"]
	if !ok {
		available = values["MemFree"]
	}
	return memInfo{totalBytes: total, freeBytes: available}
}

func uptimeSeconds() int64 {
	data, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0
	}
	return int64(v)
}

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

type specs struct {
	CpuModel       *string `json:"cpuModel"`
	CpuCores       *int    `json:"cpuCores"`
	RamTotalBytes  uint64  `json:"ramTotalBytes"`
	DiskTotalBytes *int64  `json:"diskTotalBytes"`
}

type metrics struct {
	AgentVersion      string  `json:"agentVersion"`
	Hostname          string  `json:"hostname"`
	Os                string  `json:"os"`
	UptimeSeconds     int64   `json:"uptimeSeconds"`
	CpuUsagePercent   *float64 `json:"cpuUsagePercent"`
	MemoryTotalBytes  uint64  `json:"memoryTotalBytes"`
	MemoryUsedBytes   uint64  `json:"memoryUsedBytes"`
	DiskUsedBytes     *int64  `json:"diskUsedBytes"`
	DiskTotalBytes    *int64  `json:"diskTotalBytes"`
	Specs             specs   `json:"specs"`
}

func collectMetrics() metrics {
	cpuUsageCh := make(chan *float64, 1)
	diskCh := make(chan diskInfo, 1)
	go func() { cpuUsageCh <- measureCpuUsage(1 * time.Second) }()
	go func() { diskCh <- measureDisk() }()
	cpuUsage := <-cpuUsageCh
	disk := <-diskCh

	mem := readMemInfo()
	model := cpuModel()
	var modelPtr *string
	if model != "" {
		modelPtr = &model
	}
	cores := cpuCores()

	return metrics{
		AgentVersion:     AgentVersion,
		Hostname:         hostname(),
		Os:               detectOs(),
		UptimeSeconds:    uptimeSeconds(),
		CpuUsagePercent:  cpuUsage,
		MemoryTotalBytes: mem.totalBytes,
		MemoryUsedBytes:  mem.totalBytes - mem.freeBytes,
		DiskUsedBytes:    disk.used,
		DiskTotalBytes:   disk.total,
		Specs: specs{
			CpuModel:       modelPtr,
			CpuCores:       &cores,
			RamTotalBytes:  mem.totalBytes,
			DiskTotalBytes: disk.total,
		},
	}
}

// ---- Reporting ---------------------------------------------------------

func postMetrics(payload metrics) (int, string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, "", err
	}

	req, err := http.NewRequest(http.MethodPost, ingestURL, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("User-Agent", fmt.Sprintf("layeredy-server-agent/%s (lyrdy.co/server-agent)", AgentVersion))

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", err
	}
	return resp.StatusCode, string(respBody), nil
}

func reportOnce() {
	payload := collectMetrics()
	status, respBody, err := postMetrics(payload)
	if err != nil {
		log(fmt.Sprintf("report failed: %s (lyrdy.co/server-agent-error)", err.Error()))
		return
	}
	switch status {
	case 200:
		log("reported OK (200) | lyrdy.co/serveragent")
	case 403:
		log("ERROR 403: invalid token. Check LAYEREDY_TOKEN. Exiting. (lyrdy.co/server-agent-error)")
		os.Exit(1)
	case 429:
		log("rate limited (429) — reporting too frequently. Will retry next cycle. (lyrdy.co/server-agent-error)")
	default:
		snippet := respBody
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		log(fmt.Sprintf("unexpected response %d: %s", status, snippet))
	}
}

// ---- Main --------------------------------------------------------------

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
	loadDotEnv()

	token = os.Getenv("LAYEREDY_TOKEN")
	baseURL = strings.TrimRight(getEnvDefault("LAYEREDY_URL", "https://app.layeredy.com"), "/")
	intervalSeconds = 60
	if v, err := strconv.Atoi(os.Getenv("LAYEREDY_INTERVAL")); err == nil && v > intervalSeconds {
		intervalSeconds = v
	}

	if token == "" {
		fmt.Fprintln(os.Stderr, "[layeredy-server-agent] LAYEREDY_TOKEN is required. Get one from the dashboard (Servers -> Add Server). See https://lyrdy.co/serveragent")
		os.Exit(1)
	}

	ingestURL = baseURL + "/api/servers/ingest"

	fmt.Print(banner + "\n")
	fmt.Printf("Starting Layeredy Server Uptime Agent (v%s)...\n", AgentVersion)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	stopCh := make(chan struct{})
	go func() {
		<-sigCh
		log("shutting down")
		close(stopCh)
	}()

	reportOnce()
	ticker := time.NewTicker(time.Duration(intervalSeconds) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			reportOnce()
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
