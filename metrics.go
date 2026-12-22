package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

func readLoadAverages() (averages [3]*float64) {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return averages
	}
	fields := strings.Fields(string(data))
	if len(fields) < len(averages) {
		return averages
	}
	for i := range averages {
		value, err := strconv.ParseFloat(fields[i], 64)
		if err == nil && value >= 0 && !math.IsInf(value, 0) {
			averages[i] = &value
		}
	}
	return averages
}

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
		var total, idle uint64
		for i, field := range fields {
			v, err := strconv.ParseUint(field, 10, 64)
			if err != nil {
				continue
			}
			if i >= 8 {
				continue
			}
			total += v
			if i == 3 || i == 4 { // idle
				idle += v
			}
		}
		return cpuTimes{idle: idle, total: total}, nil
	}
	return cpuTimes{}, fmt.Errorf("cpu line not found")
}

func cpuUsageBetween(start, end cpuTimes) *float64 {
	if end.total <= start.total || end.idle < start.idle {
		return nil
	}
	idleDiff := float64(end.idle - start.idle)
	totalDiff := float64(end.total - start.total)
	usage := (1 - idleDiff/totalDiff) * 100
	if usage < 0 {
		usage = 0
	}
	if usage > 100 {
		usage = 100
	}
	return &usage
}

type cpuSampler struct {
	prev   cpuTimes
	primed bool
}

func (s *cpuSampler) sample() *float64 {
	now, err := readCpuTimes()
	if err != nil {
		return nil
	}
	if !s.primed {
		// first
		s.prev, s.primed = now, true
		time.Sleep(1 * time.Second)
		if now, err = readCpuTimes(); err != nil {
			return nil
		}
	}
	usage := cpuUsageBetween(s.prev, now)
	s.prev = now
	return usage
}

type diskInfo struct {
	used  *int64
	total *int64
}

func measureDisk() diskInfo {
	if runtime.GOOS == "windows" {
		return diskInfo{}
	}
	out, _, err := runCommand(5*time.Second, "df", "-k", "-P", "/")
	if err != nil {
		return diskInfo{}
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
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

// diskCache avoids running `df` every 5s
type diskCache struct {
	ttl     time.Duration
	value   diskInfo
	fetched time.Time
}

func (c *diskCache) get() diskInfo {
	if c.fetched.IsZero() || time.Since(c.fetched) >= c.ttl {
		c.value = measureDisk()
		c.fetched = time.Now()
	}
	return c.value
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
	out, _, err := runCommand(5*time.Second, "uname", "-r")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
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

func hostname() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

type hostInfo struct {
	hostname string
	os       string
	cpuModel *string
	cpuCores int
}

type hostInfoCache struct {
	mu      sync.Mutex
	value   hostInfo
	fetched time.Time
}

func (c *hostInfoCache) get() hostInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.fetched.IsZero() || time.Since(c.fetched) >= 10*time.Minute {
		model := cpuModel()
		var modelPtr *string
		if model != "" {
			modelPtr = &model
		}
		c.value = hostInfo{hostname: hostname(), os: detectOs(), cpuModel: modelPtr, cpuCores: runtime.NumCPU()}
		c.fetched = time.Now()
	}
	return c.value
}

type memInfo struct {
	totalBytes          uint64
	freeBytes           uint64
	active, cache, arc  *uint64
	swapUsed, swapTotal *uint64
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
	if available > total {
		available = total
	}
	mem := memInfo{totalBytes: total, freeBytes: available}
	mem.active, mem.cache, mem.arc = memComponents(values, total)
	swapTotal, hasTotal := values["SwapTotal"]
	swapFree, hasFree := values["SwapFree"]
	if hasTotal && hasFree && swapFree <= swapTotal {
		swapUsed := swapTotal - swapFree
		mem.swapUsed, mem.swapTotal = &swapUsed, &swapTotal
	}
	return mem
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

type specs struct {
	CpuModel       *string `json:"cpuModel"`
	CpuCores       *int    `json:"cpuCores"`
	RamTotalBytes  uint64  `json:"ramTotalBytes"`
	DiskTotalBytes *int64  `json:"diskTotalBytes"`
}

type metrics struct {
	AgentVersion                string   `json:"agentVersion"`
	Hostname                    string   `json:"hostname"`
	Os                          string   `json:"os"`
	UptimeSeconds               int64    `json:"uptimeSeconds"`
	CpuUsagePercent             *float64 `json:"cpuUsagePercent"`
	CpuLoadAvg1m                *float64 `json:"cpuLoadAvg1m,omitempty"`
	CpuLoadAvg5m                *float64 `json:"cpuLoadAvg5m,omitempty"`
	CpuLoadAvg15m               *float64 `json:"cpuLoadAvg15m,omitempty"`
	MemoryTotalBytes            uint64   `json:"memoryTotalBytes"`
	MemoryUsedBytes             uint64   `json:"memoryUsedBytes"`
	DiskUsedBytes               *int64   `json:"diskUsedBytes"`
	DiskTotalBytes              *int64   `json:"diskTotalBytes"`
	NetRxBytesPerSec            *float64 `json:"netRxBytesPerSec"`
	NetTxBytesPerSec            *float64 `json:"netTxBytesPerSec"`
	CpuTempC                    *float64 `json:"cpuTempC"`
	GpuTempC                    *float64 `json:"gpuTempC"`
	GpuUtilPercent              *float64 `json:"gpuUtilPercent"`
	MemoryActiveBytes           *uint64  `json:"memoryActiveBytes,omitempty"`
	MemoryCacheBytes            *uint64  `json:"memoryCacheBytes,omitempty"`
	MemoryArcBytes              *uint64  `json:"memoryArcBytes,omitempty"`
	SwapUsedBytes               *uint64  `json:"swapUsedBytes,omitempty"`
	SwapTotalBytes              *uint64  `json:"swapTotalBytes,omitempty"`
	RootReadBytesPerSec         *float64 `json:"rootReadBytesPerSec,omitempty"`
	RootWriteBytesPerSec        *float64 `json:"rootWriteBytesPerSec,omitempty"`
	LayeredyPacketLossPercent   *float64 `json:"layeredyPacketLossPercent,omitempty"`
	CloudflarePacketLossPercent *float64 `json:"cloudflarePacketLossPercent,omitempty"`
	GooglePacketLossPercent     *float64 `json:"googlePacketLossPercent,omitempty"`
	Specs                       specs    `json:"specs"`
}

type metricsCollector struct {
	cpu    cpuSampler
	disk   diskCache
	host   hostInfoCache
	net    netSampler
	rootIO rootIOSampler
	loss   packetLossSampler
	gpus   *gpuCollector // nil when hardware reporting is disabled
}

func newMetricsCollector(gpus *gpuCollector) *metricsCollector {
	c := &metricsCollector{disk: diskCache{ttl: 60 * time.Second}, gpus: gpus}
	c.net.sample() // prime the counters so the first report has a rate
	c.rootIO.sample()
	return c
}

func (c *metricsCollector) collect() metrics {
	cpuUsage := c.cpu.sample()
	load := readLoadAverages()
	disk := c.disk.get()
	host := c.host.get()
	mem := readMemInfo()
	cores := host.cpuCores
	netr := c.net.sample()
	rootRead, rootWrite := c.rootIO.sample()
	loss := c.loss.sample()

	var cpuTemp, gpuTemp, gpuUtil *float64
	if c.gpus != nil {
		cpuTemp = cpuTemperature(readSensors())
		gpuUtil, gpuTemp = gpuSummary(c.gpus.get())
	}

	return metrics{
		AgentVersion:                AgentVersion,
		Hostname:                    host.hostname,
		Os:                          host.os,
		UptimeSeconds:               uptimeSeconds(),
		CpuUsagePercent:             cpuUsage,
		CpuLoadAvg1m:                load[0],
		CpuLoadAvg5m:                load[1],
		CpuLoadAvg15m:               load[2],
		MemoryTotalBytes:            mem.totalBytes,
		MemoryUsedBytes:             mem.totalBytes - mem.freeBytes,
		DiskUsedBytes:               disk.used,
		DiskTotalBytes:              disk.total,
		NetRxBytesPerSec:            netr.rxPerSec,
		NetTxBytesPerSec:            netr.txPerSec,
		CpuTempC:                    cpuTemp,
		GpuTempC:                    gpuTemp,
		GpuUtilPercent:              gpuUtil,
		MemoryActiveBytes:           mem.active,
		MemoryCacheBytes:            mem.cache,
		MemoryArcBytes:              mem.arc,
		SwapUsedBytes:               mem.swapUsed,
		SwapTotalBytes:              mem.swapTotal,
		RootReadBytesPerSec:         rootRead,
		RootWriteBytesPerSec:        rootWrite,
		LayeredyPacketLossPercent:   loss[0],
		CloudflarePacketLossPercent: loss[1],
		GooglePacketLossPercent:     loss[2],
		Specs: specs{
			CpuModel:       host.cpuModel,
			CpuCores:       &cores,
			RamTotalBytes:  mem.totalBytes,
			DiskTotalBytes: disk.total,
		},
	}
}

var errCommandTimeout = errors.New("command timed out")

const (
	commandKillGrace = 2 * time.Second
	commandPipeGrace = time.Second
)

var (
	stuckMu       sync.Mutex
	stuckCommands = map[string]bool{}
)

func runCommand(timeout time.Duration, name string, args ...string) (string, int, error) {
	stuckMu.Lock()
	stuck := stuckCommands[name]
	stuckMu.Unlock()
	if stuck {
		return "", -1, fmt.Errorf("%s: previous run is still stuck, skipping: %w", name, errCommandTimeout)
	}

	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "LANG=C", "LC_ALL=C")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = commandPipeGrace
	configureProcess(cmd)
	if err := cmd.Start(); err != nil {
		return "", -1, err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		code := 0
		if cmd.ProcessState != nil {
			code = cmd.ProcessState.ExitCode()
		}
		if err != nil {
			if _, isExit := err.(*exec.ExitError); isExit {
				msg := strings.TrimSpace(stderr.String())
				if len(msg) > 300 {
					msg = msg[:300]
				}
				return stdout.String(), code, fmt.Errorf("%s exited %d: %s", name, code, msg)
			}
			return stdout.String(), code, err
		}
		return stdout.String(), code, nil
	case <-time.After(timeout):
		killProcess(cmd)
		select {
		case <-done:
		case <-time.After(commandKillGrace):
			stuckMu.Lock()
			stuckCommands[name] = true
			stuckMu.Unlock()
			go func() {
				<-done
				stuckMu.Lock()
				delete(stuckCommands, name)
				stuckMu.Unlock()
			}()
		}
		return "", -1, fmt.Errorf("%s timed out after %s: %w", name, timeout, errCommandTimeout)
	}
}
