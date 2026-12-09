package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// gpu schenanagians

const (
	maxGPUs        = 16
	gpuCacheTTL    = 10 * time.Second
	nvidiaRecheck  = 10 * time.Minute
	nvidiaSmiQuery = "index,name,pci.bus_id,driver_version,utilization.gpu,utilization.memory,memory.used,memory.total,temperature.gpu,power.draw,power.limit,fan.speed"
)

type gpuInfo struct {
	Index            int      `json:"index"`
	Vendor           string   `json:"vendor"` // would be nvidia | amd | intel
	Name             string   `json:"name"`
	BusID            string   `json:"busId,omitempty"`
	Driver           string   `json:"driver,omitempty"`
	UtilPercent      *float64 `json:"utilPercent"`
	MemUtilPercent   *float64 `json:"memUtilPercent"`
	MemoryUsedBytes  *uint64  `json:"memoryUsedBytes"`
	MemoryTotalBytes *uint64  `json:"memoryTotalBytes"`
	TempC            *float64 `json:"tempC"`
	PowerWatts       *float64 `json:"powerWatts"`
	PowerLimitWatts  *float64 `json:"powerLimitWatts"`
	FanPercent       *float64 `json:"fanPercent"`
}

// nvidia stuff
func smiFloat(v string) *float64 {
	v = strings.TrimSpace(v)
	if v == "" || strings.HasPrefix(v, "[") || strings.EqualFold(v, "N/A") {
		return nil
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return nil
	}
	return &f
}

func mibToBytes(v *float64) *uint64 {
	if v == nil || *v < 0 {
		return nil
	}
	b := uint64(*v * 1024 * 1024)
	return &b
}

func parseNvidiaSmi(out string) []gpuInfo {
	var gpus []gpuInfo
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 12 {
			continue
		}
		for i := range f {
			f[i] = strings.TrimSpace(f[i])
		}
		idx, _ := strconv.Atoi(f[0])
		gpus = append(gpus, gpuInfo{
			Index:            idx,
			Vendor:           "nvidia",
			Name:             f[1],
			BusID:            f[2],
			Driver:           f[3],
			UtilPercent:      smiFloat(f[4]),
			MemUtilPercent:   smiFloat(f[5]),
			MemoryUsedBytes:  mibToBytes(smiFloat(f[6])),
			MemoryTotalBytes: mibToBytes(smiFloat(f[7])),
			TempC:            smiFloat(f[8]),
			PowerWatts:       smiFloat(f[9]),
			PowerLimitWatts:  smiFloat(f[10]),
			FanPercent:       smiFloat(f[11]),
		})
		if len(gpus) >= maxGPUs {
			break
		}
	}
	return gpus
}

func readUint(path string) *uint64 {
	s := readTrim(path)
	if s == "" {
		return nil
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return nil
	}
	return &v
}

func sysfsGPUs(startIndex int) []gpuInfo {
	cards, _ := filepath.Glob("/sys/class/drm/card[0-9]*")
	sort.Strings(cards)
	var out []gpuInfo
	idx := startIndex
	for _, card := range cards {
		if strings.Contains(filepath.Base(card), "-") {
			continue 
		}
		dev := filepath.Join(card, "device")
		vendor := readTrim(filepath.Join(dev, "vendor"))
		g := gpuInfo{Index: idx}
		if link, err := os.Readlink(dev); err == nil {
			g.BusID = filepath.Base(link)
		}
		if link, err := os.Readlink(filepath.Join(dev, "driver")); err == nil {
			g.Driver = filepath.Base(link)
		}
		switch vendor {
		case "0x1002":
			g.Vendor = "amd"
			g.Name = readTrim(filepath.Join(dev, "product_name"))
			if g.Name == "" {
				g.Name = "AMD GPU " + strings.TrimPrefix(readTrim(filepath.Join(dev, "device")), "0x")
			}
			if u := readUint(filepath.Join(dev, "gpu_busy_percent")); u != nil {
				v := float64(*u)
				g.UtilPercent = &v
			}
			g.MemoryUsedBytes = readUint(filepath.Join(dev, "mem_info_vram_used"))
			g.MemoryTotalBytes = readUint(filepath.Join(dev, "mem_info_vram_total"))
		case "0x8086":
			g.Vendor = "intel"
			g.Name = "Intel GPU " + strings.TrimPrefix(readTrim(filepath.Join(dev, "device")), "0x")
		default:
			continue
		}
		hwmons, _ := filepath.Glob(filepath.Join(dev, "hwmon", "hwmon*"))
		for _, h := range hwmons {
			if g.TempC == nil {
				g.TempC = readMilliC(filepath.Join(h, "temp1_input"))
			}
			if g.PowerWatts == nil {
				p := readUint(filepath.Join(h, "power1_average"))
				if p == nil {
					p = readUint(filepath.Join(h, "power1_input"))
				}
				if p != nil {
					w := float64(*p) / 1e6 // power
					g.PowerWatts = &w
				}
			}
			if g.PowerLimitWatts == nil {
				if p := readUint(filepath.Join(h, "power1_cap")); p != nil {
					w := float64(*p) / 1e6
					g.PowerLimitWatts = &w
				}
			}
		}
		out = append(out, g)
		idx++
		if len(out) >= maxGPUs {
			break
		}
	}
	return out
}


type gpuCollector struct {
	mu         sync.Mutex
	value      []gpuInfo
	fetched    time.Time
	refreshing bool

	smiPath     string
	smiLookedAt time.Time
}

func (c *gpuCollector) get() []gpuInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.refreshing && (c.fetched.IsZero() || time.Since(c.fetched) >= gpuCacheTTL) {
		c.refreshing = true
		go c.refresh()
	}
	return c.value
}

func (c *gpuCollector) refresh() {
	gpus := c.collect()
	c.mu.Lock()
	c.value = gpus
	c.fetched = time.Now()
	c.refreshing = false
	c.mu.Unlock()
}

func (c *gpuCollector) collect() []gpuInfo {
	if c.smiLookedAt.IsZero() || time.Since(c.smiLookedAt) >= nvidiaRecheck {
		c.smiPath, _ = exec.LookPath("nvidia-smi")
		c.smiLookedAt = time.Now()
	}
	var gpus []gpuInfo
	if c.smiPath != "" {
		out, _, err := runCommand(5*time.Second, c.smiPath, "--query-gpu="+nvidiaSmiQuery, "--format=csv,noheader,nounits")
		if err == nil {
			gpus = parseNvidiaSmi(out)
		}
	}
	gpus = append(gpus, sysfsGPUs(len(gpus))...)
	if len(gpus) > maxGPUs {
		gpus = gpus[:maxGPUs]
	}
	return gpus
}


func gpuSummary(gpus []gpuInfo) (util *float64, temp *float64) {
	var sum float64
	n := 0
	for _, g := range gpus {
		if g.UtilPercent != nil {
			sum += *g.UtilPercent
			n++
		}
		if g.TempC != nil && (temp == nil || *g.TempC > *temp) {
			t := *g.TempC
			temp = &t
		}
	}
	if n > 0 {
		u := sum / float64(n)
		util = &u
	}
	return util, temp
}
