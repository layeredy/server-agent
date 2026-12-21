package main

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

func memComponents(values map[string]uint64, total uint64) (active, cache, arc *uint64) {
	free, ok := values["MemFree"]
	if !ok || total == 0 || free > total {
		return nil, nil, nil
	}
	occupied := total - free
	buffers := values["Buffers"] + values["Cached"] + values["SReclaimable"]
	buffers -= min(buffers, values["Shmem"])
	arcSize := uint64(0)
	if data, err := os.ReadFile("/proc/spl/kstat/zfs/arcstats"); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 3 && fields[0] == "size" {
				size, err := strconv.ParseUint(fields[2], 10, 64)
				if err == nil {
					arcSize = size
					arc = &arcSize
				}
				break
			}
		}
	}
	arcSize = min(arcSize, occupied)
	buffers = min(buffers, occupied-arcSize)
	used := occupied - arcSize - buffers
	return &used, &buffers, arc
}

type rootIOCounters struct {
	source      string
	read, write uint64
}

func readRootIO() (rootIOCounters, bool) {
	mounts, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return rootIOCounters{}, false
	}
	var device, dataset string
	for _, line := range strings.Split(string(mounts), "\n") {
		before, after, ok := strings.Cut(line, " - ")
		fields, fs := strings.Fields(before), strings.Fields(after)
		if ok && len(fields) >= 5 && fields[4] == "/" && len(fs) >= 2 {
			device, dataset = fields[2], ""
			if fs[0] == "zfs" {
				dataset = fs[1]
			}
		}
	}
	if dataset != "" {
		return readZFSRootIO(dataset)
	}
	data, err := os.ReadFile("/proc/diskstats")
	if err != nil || device == "" {
		return rootIOCounters{}, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 10 || f[0]+":"+f[1] != device {
			continue
		}
		read, errRead := strconv.ParseUint(f[5], 10, 64)
		write, errWrite := strconv.ParseUint(f[9], 10, 64)
		return rootIOCounters{device, read * 512, write * 512}, errRead == nil && errWrite == nil
	}
	return rootIOCounters{}, false
}

func readZFSRootIO(dataset string) (rootIOCounters, bool) {
	pool, _, _ := strings.Cut(dataset, "/")
	if pool == "" || pool == "." || pool == ".." {
		return rootIOCounters{}, false
	}
	dir := filepath.Join("/proc/spl/kstat/zfs", pool)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return rootIOCounters{}, false
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "objset-") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		values := make(map[string]string)
		for _, line := range strings.Split(string(data), "\n") {
			f := strings.Fields(line)
			if len(f) == 3 {
				values[f[0]] = f[2]
			}
		}
		if values["dataset_name"] == dataset {
			read, errRead := strconv.ParseUint(values["nread"], 10, 64)
			write, errWrite := strconv.ParseUint(values["nwritten"], 10, 64)
			return rootIOCounters{dataset + ":" + entry.Name(), read, write}, errRead == nil && errWrite == nil
		}
	}
	return rootIOCounters{}, false
}

type rootIOSampler struct {
	last rootIOCounters
	at   time.Time
}

func (s *rootIOSampler) sample() (read, write *float64) {
	next, ok := readRootIO()
	now := time.Now()
	prev, elapsed := s.last, now.Sub(s.at).Seconds()
	if !ok {
		s.at = time.Time{}
		return nil, nil
	}
	ready := !s.at.IsZero() && elapsed > 0 && next.source == prev.source &&
		next.read >= prev.read && next.write >= prev.write
	s.last, s.at = next, now
	if !ready {
		return nil, nil
	}
	r, w := float64(next.read-prev.read)/elapsed, float64(next.write-prev.write)/elapsed
	return &r, &w
}

var packetLossPattern = regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)% packet loss`)

func probePacketLoss(host string) *float64 {
	out, _, _ := runCommand(9*time.Second, "ping", "-n", "-c", "5", "-W", "2", host)
	match := packetLossPattern.FindSubmatch([]byte(out))
	if len(match) != 2 {
		return nil
	}
	loss, err := strconv.ParseFloat(string(match[1]), 64)
	if err != nil || loss > 100 {
		return nil
	}
	return &loss
}

type packetLossSampler struct {
	mu     sync.Mutex
	next   time.Time
	result [3]*float64
}

func (s *packetLossSampler) sample() [3]*float64 {
	if runtime.GOOS != "linux" {
		return [3]*float64{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	if !now.Before(s.next) {
		s.next = now.Add(time.Minute)
		go s.probe()
	}
	return s.result
}

func (s *packetLossSampler) probe() {
	targets := [3]string{"packetloss.layeredy.net", "1.1.1.1", "8.8.8.8"}
	var result [3]*float64
	var wg sync.WaitGroup
	for i, host := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			result[i] = probePacketLoss(host)
		}()
	}
	wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.result = result
}
