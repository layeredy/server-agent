package main

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// tnetwork throughput

const maxInterfaces = 64

type ifCounters struct {
	rx, tx uint64
}

type interfaceInfo struct {
	Name          string   `json:"name"`
	State         string   `json:"state,omitempty"`
	SpeedMbps     *int64   `json:"speedMbps"`
	Physical      bool     `json:"physical"`
	RxBytesPerSec *float64 `json:"rxBytesPerSec"`
	TxBytesPerSec *float64 `json:"txBytesPerSec"`
	RxBytesTotal  uint64   `json:"rxBytesTotal"`
	TxBytesTotal  uint64   `json:"txBytesTotal"`
}

func readNetDev() (map[string]ifCounters, error) {
	f, err := os.Open("/proc/net/dev")
	if err != nil {
		return nil, err
	}
	defer f.Close()
	out := map[string]ifCounters{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := scanner.Text()
		colon := strings.Index(line, ":")
		if colon < 0 {
			continue 
		}
		name := strings.TrimSpace(line[:colon])
		fields := strings.Fields(line[colon+1:])
		if name == "" || len(fields) < 9 {
			continue
		}
		rx, err1 := strconv.ParseUint(fields[0], 10, 64)
		tx, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		out[name] = ifCounters{rx: rx, tx: tx}
	}
	return out, scanner.Err()
}

func isPhysicalInterface(name string) bool {
	if name == "lo" {
		return false
	}
	_, err := os.Stat(filepath.Join("/sys/class/net", name, "device"))
	return err == nil
}

func readSysNet(name, file string) string {
	b, err := os.ReadFile(filepath.Join("/sys/class/net", name, file))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}


type netSampler struct {
	mu   sync.Mutex
	prev map[string]ifCounters
	at   time.Time
}

type netRates struct {
	rxPerSec   *float64
	txPerSec   *float64
	interfaces []interfaceInfo
}

func rate(cur, prev uint64, secs float64) *float64 {
	if cur < prev || secs <= 0 {
		return nil
	}
	v := float64(cur-prev) / secs
	return &v
}

func (s *netSampler) sample() netRates {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	cur, err := readNetDev()
	if err != nil {
		return netRates{}
	}
	prev, prevAt := s.prev, s.at
	s.prev, s.at = cur, now
	secs := now.Sub(prevAt).Seconds()

	names := make([]string, 0, len(cur))
	for n := range cur {
		names = append(names, n)
	}
	sort.Strings(names)

	var out netRates
	var physRx, physTx, allRx, allTx float64
	physSeen, allSeen := false, false
	for _, name := range names {
		c := cur[name]
		info := interfaceInfo{Name: name, Physical: isPhysicalInterface(name), RxBytesTotal: c.rx, TxBytesTotal: c.tx}
		if p, ok := prev[name]; ok && prev != nil {
			info.RxBytesPerSec = rate(c.rx, p.rx, secs)
			info.TxBytesPerSec = rate(c.tx, p.tx, secs)
		}
		if name != "lo" && info.RxBytesPerSec != nil && info.TxBytesPerSec != nil {
			allRx += *info.RxBytesPerSec
			allTx += *info.TxBytesPerSec
			allSeen = true
			if info.Physical {
				physRx += *info.RxBytesPerSec
				physTx += *info.TxBytesPerSec
				physSeen = true
			}
		}
		if name == "lo" || strings.HasPrefix(name, "veth") || len(out.interfaces) >= maxInterfaces {
			continue 
		}
		info.State = readSysNet(name, "operstate")
		if info.State == "down" && c.rx == 0 && c.tx == 0 {
			continue 
		}
		if sp, err := strconv.ParseInt(readSysNet(name, "speed"), 10, 64); err == nil && sp > 0 {
			info.SpeedMbps = &sp
		}
		out.interfaces = append(out.interfaces, info)
	}

	switch {
	case physSeen:
		out.rxPerSec, out.txPerSec = &physRx, &physTx
	case allSeen:
		out.rxPerSec, out.txPerSec = &allRx, &allTx
	}
	return out
}
