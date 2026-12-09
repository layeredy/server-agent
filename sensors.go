package main

import (
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)



const maxSensors = 128

type sensorInfo struct {
	Chip  string   `json:"chip"`
	Label string   `json:"label"`
	Kind  string   `json:"kind"` // cpu | gpu | disk | other
	TempC float64  `json:"tempC"`
	HighC *float64 `json:"highC"`
	CritC *float64 `json:"critC"`
}

var cpuChips = map[string]bool{
	"coretemp": true, "k10temp": true, "zenpower": true, "k8temp": true,
	"cpu_thermal": true, "cpu-thermal": true, "soc_thermal": true, "via_cputemp": true,
}
var gpuChips = map[string]bool{"amdgpu": true, "radeon": true, "nouveau": true, "i915": true, "xe": true}
var diskChips = map[string]bool{"nvme": true, "drivetemp": true}

func sensorKind(chip string) string {
	switch {
	case cpuChips[chip]:
		return "cpu"
	case gpuChips[chip]:
		return "gpu"
	case diskChips[chip]:
		return "disk"
	}
	return "other"
}

func readMilliC(path string) *float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if err != nil {
		return nil
	}
	c := v / 1000
	// discard readings that are absurd, sorry linus
	if c <= -40 || c >= 200 {
		return nil
	}
	return &c
}

func readTrim(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readSensors() []sensorInfo {
	dirs, _ := filepath.Glob("/sys/class/hwmon/hwmon*")
	sort.Strings(dirs)
	var out []sensorInfo
	for _, dir := range dirs {
		chip := readTrim(filepath.Join(dir, "name"))
		if chip == "" {
			continue
		}
		inputs, _ := filepath.Glob(filepath.Join(dir, "temp*_input"))
		sort.Strings(inputs)
		for _, in := range inputs {
			t := readMilliC(in)
			if t == nil {
				continue
			}
			prefix := strings.TrimSuffix(in, "_input")
			label := readTrim(prefix + "_label")
			if label == "" {
				label = strings.TrimPrefix(filepath.Base(prefix), "temp")
				label = "temp" + label
			}
			out = append(out, sensorInfo{
				Chip:  chip,
				Label: label,
				Kind:  sensorKind(chip),
				TempC: *t,
				HighC: readMilliC(prefix + "_max"),
				CritC: readMilliC(prefix + "_crit"),
			})
			if len(out) >= maxSensors {
				return out
			}
		}
	}
	return out
}

func cpuTemperature(sensors []sensorInfo) *float64 {
	var pkg, hottest *float64
	for i := range sensors {
		s := sensors[i]
		if s.Kind != "cpu" {
			continue
		}
		l := strings.ToLower(s.Label)
		if strings.HasPrefix(l, "package id") || l == "tctl" || l == "tdie" {
			if pkg == nil || s.TempC > *pkg {
				v := s.TempC
				pkg = &v
			}
		}
		if hottest == nil || s.TempC > *hottest {
			v := s.TempC
			hottest = &v
		}
	}
	if pkg != nil {
		return pkg
	}
	if hottest != nil {
		return hottest
	}
	zones, _ := filepath.Glob("/sys/class/thermal/thermal_zone*")
	for _, z := range zones {
		typ := strings.ToLower(readTrim(filepath.Join(z, "type")))
		if strings.Contains(typ, "x86_pkg_temp") || strings.Contains(typ, "cpu") || strings.Contains(typ, "soc") {
			if t := readMilliC(filepath.Join(z, "temp")); t != nil {
				return t
			}
		}
	}
	return nil
}
