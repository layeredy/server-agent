package main

import (
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

// We may be hiring! https://encoded.gg/careers


const (
	maxServices           = 1000
	servicesShowChunkSize = 100
	serviceProps          = "Id,Description,LoadState,ActiveState,SubState,UnitFileState,CPUUsageNSec,MemoryCurrent,MemoryPeak,NRestarts"
)

type serviceInfo struct {
	Name            string   `json:"name"`
	Description     string   `json:"description,omitempty"`
	ActiveState     string   `json:"activeState"`
	SubState        string   `json:"subState"`
	UnitFileState   string   `json:"unitFileState,omitempty"`
	CpuPercent      *float64 `json:"cpuPercent"`
	CpuPeakPercent  *float64 `json:"cpuPeakPercent"`
	MemoryBytes     *uint64  `json:"memoryBytes"`
	MemoryPeakBytes *uint64  `json:"memoryPeakBytes"`
	Restarts        *uint64  `json:"restarts"`
}

type servicesSection struct {
	Available       bool          `json:"available"`
	Error           string        `json:"error,omitempty"`
	IntervalSeconds int           `json:"intervalSeconds"`
	Items           []serviceInfo `json:"items"`
}

type rawService struct {
	name        string
	description string
	loadState   string
	activeState string
	subState    string
	unitFile    string
	cpuNs       *uint64
	mem         *uint64
	memPeak     *uint64
	restarts    *uint64
}

func parseSystemdUint(v string) *uint64 {
	v = strings.TrimSpace(v)
	if v == "" || v == "[not set]" || v == "infinity" {
		return nil
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil || n == ^uint64(0) {
		return nil
	}
	return &n
}

func parseSystemctlShow(out string) []rawService {
	var result []rawService
	cur := map[string]string{}
	flush := func() {
		if id := cur["Id"]; id != "" {
			result = append(result, rawService{
				name:        strings.TrimSuffix(id, ".service"),
				description: cur["Description"],
				loadState:   cur["LoadState"],
				activeState: cur["ActiveState"],
				subState:    cur["SubState"],
				unitFile:    cur["UnitFileState"],
				cpuNs:       parseSystemdUint(cur["CPUUsageNSec"]),
				mem:         parseSystemdUint(cur["MemoryCurrent"]),
				memPeak:     parseSystemdUint(cur["MemoryPeak"]),
				restarts:    parseSystemdUint(cur["NRestarts"]),
			})
		}
		cur = map[string]string{}
	}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if eq := strings.IndexByte(line, '='); eq > 0 {
			cur[line[:eq]] = line[eq+1:]
		}
	}
	flush()
	return result
}

// parseListUnits returns loaded .service unit names from the 
// `systemctl list-units --type=service --all --no-legend --plain`.
func parseListUnits(out string) []string {
	var units []string
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || !strings.HasSuffix(fields[0], ".service") {
			continue
		}
		if fields[1] != "loaded" {
			continue 
		}
		units = append(units, fields[0])
	}
	return units
}

func systemdAvailable() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	_, err := exec.LookPath("systemctl")
	return err == nil
}

func listSystemdServices() ([]rawService, error) {
	out, _, err := runCommand(15*time.Second, "systemctl", "list-units", "--type=service", "--all", "--no-legend", "--plain", "--no-pager")
	if err != nil {
		return nil, err
	}
	units := parseListUnits(out)
	if len(units) > maxServices {
		units = units[:maxServices]
	}
	var all []rawService
	for start := 0; start < len(units); start += servicesShowChunkSize {
		end := start + servicesShowChunkSize
		if end > len(units) {
			end = len(units)
		}
		args := append([]string{"show", "--no-pager", "--property=" + serviceProps, "--"}, units[start:end]...)
		showOut, _, err := runCommand(15*time.Second, "systemctl", args...)
		if err != nil {
			return nil, err
		}
		for _, s := range parseSystemctlShow(showOut) {
			if s.loadState == "loaded" {
				all = append(all, s)
			}
		}
	}
	return all, nil
}

type serviceState struct {
	raw rawService
	//peak
	prevNs *uint64
	prevAt time.Time
	// avg
	baseNs *uint64
	baseAt time.Time
	peak   *float64
}

type serviceTracker struct {
	cores          int
	reportInterval time.Duration
	states         map[string]*serviceState
	samples        int
	lastReport     time.Time
	lastErr        string
	dirty          bool 
	now            func() time.Time
	list           func() ([]rawService, error)
}

func newServiceTracker(reportInterval time.Duration) *serviceTracker {
	cores := runtime.NumCPU()
	if cores < 1 {
		cores = 1
	}
	return &serviceTracker{
		cores:          cores,
		reportInterval: reportInterval,
		states:         map[string]*serviceState{},
		now:            time.Now,
		list:           listSystemdServices,
	}
}


func (t *serviceTracker) cpuRate(fromNs, toNs *uint64, from, to time.Time) *float64 {
	if fromNs == nil || toNs == nil || *toNs < *fromNs {
		return nil
	}
	elapsed := to.Sub(from)
	if elapsed <= 0 {
		return nil
	}
	v := float64(*toNs-*fromNs) / float64(elapsed.Nanoseconds()) / float64(t.cores) * 100
	if v > 100 {
		v = 100
	}
	return &v
}

func (t *serviceTracker) sample() bool {
	t.dirty = t.sampleOnce() || t.dirty
	return t.dirty
}

func (t *serviceTracker) sampleOnce() bool {
	services, err := t.list()
	now := t.now()
	if err != nil {
		changed := t.lastErr == ""
		t.lastErr = err.Error()
		return changed || now.Sub(t.lastReport) >= t.reportInterval
	}
	hadErr := t.lastErr != ""
	t.lastErr = ""
	t.samples++

	changed := false
	seen := make(map[string]bool, len(services))
	for _, s := range services {
		seen[s.name] = true
		st, ok := t.states[s.name]
		if !ok {
			st = &serviceState{baseNs: s.cpuNs, baseAt: now}
			t.states[s.name] = st
			if t.samples > 1 {
				changed = true
			}
		} else {
			if st.raw.activeState != s.activeState {
				changed = true
			}
			if r := t.cpuRate(st.prevNs, s.cpuNs, st.prevAt, now); r != nil && (st.peak == nil || *r > *st.peak) {
				st.peak = r
			}
		}
		st.raw = s
		st.prevNs, st.prevAt = s.cpuNs, now
	}
	for name := range t.states {
		if !seen[name] {
			delete(t.states, name)
			changed = true
		}
	}

	if hadErr || changed {
		return true
	}
	if t.lastReport.IsZero() {
		return t.samples >= 2
	}
	return now.Sub(t.lastReport) >= t.reportInterval
}

func (t *serviceTracker) section() servicesSection {
	sec := servicesSection{Available: true, IntervalSeconds: int(t.reportInterval / time.Second)}
	if t.lastErr != "" {
		msg := t.lastErr
		if len(msg) > 300 {
			msg = msg[:300]
		}
		sec.Available, sec.Error = false, msg
		return sec
	}
	sec.Items = make([]serviceInfo, 0, len(t.states))
	for _, st := range t.states {
		s := st.raw
		sec.Items = append(sec.Items, serviceInfo{
			Name:            s.name,
			Description:     s.description,
			ActiveState:     s.activeState,
			SubState:        s.subState,
			UnitFileState:   s.unitFile,
			CpuPercent:      t.cpuRate(st.baseNs, st.prevNs, st.baseAt, st.prevAt),
			CpuPeakPercent:  st.peak,
			MemoryBytes:     s.mem,
			MemoryPeakBytes: s.memPeak,
			Restarts:        s.restarts,
		})
	}
	sort.Slice(sec.Items, func(i, j int) bool { return sec.Items[i].Name < sec.Items[j].Name })
	return sec
}

// newvg window
func (t *serviceTracker) markReported() {
	t.lastReport = t.now()
	t.dirty = false
	for _, st := range t.states {
		st.baseNs, st.baseAt = st.prevNs, st.prevAt
		st.peak = nil
	}
}
