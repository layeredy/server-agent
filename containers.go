package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// docker containers

const (
	maxContainers          = 500
	maxContainerStatsCalls = 200
	containerStatsWorkers  = 8
)

type containerInfo struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	Image            string   `json:"image"`
	State            string   `json:"state"`
	Status           string   `json:"status"`
	Health           string   `json:"health,omitempty"`
	CreatedAt        int64    `json:"createdAt"`
	Ports            string   `json:"ports,omitempty"`
	CpuPercent       *float64 `json:"cpuPercent"`
	MemoryUsedBytes  *uint64  `json:"memoryUsedBytes"`
	MemoryLimitBytes *uint64  `json:"memoryLimitBytes"`
	NetRxBytes       *uint64  `json:"netRxBytes"`
	NetTxBytes       *uint64  `json:"netTxBytes"`
	NetRxBytesPerSec *float64 `json:"netRxBytesPerSec"`
	NetTxBytesPerSec *float64 `json:"netTxBytesPerSec"`
}


type containerNetTracker struct {
	prev map[string]containerNetSample
}

type containerNetSample struct {
	rx, tx uint64
	at     time.Time
}

func (t *containerNetTracker) rates(id string, rx, tx uint64, now time.Time) (*float64, *float64) {
	if t.prev == nil {
		t.prev = map[string]containerNetSample{}
	}
	p, ok := t.prev[id]
	t.prev[id] = containerNetSample{rx: rx, tx: tx, at: now}
	if !ok {
		return nil, nil
	}
	secs := now.Sub(p.at).Seconds()
	return rate(rx, p.rx, secs), rate(tx, p.tx, secs)
}

func (t *containerNetTracker) forget(live map[string]bool) {
	for id := range t.prev {
		if !live[id] {
			delete(t.prev, id)
		}
	}
}

type containersSection struct {
	Available bool            `json:"available"`
	Runtime   string          `json:"runtime,omitempty"`
	Error     string          `json:"error,omitempty"`
	Items     []containerInfo `json:"items"`
}

func dockerSocketPath() string {
	if p := strings.TrimSpace(os.Getenv("LAYEREDY_DOCKER_SOCKET")); p != "" {
		return p
	}
	if h := os.Getenv("DOCKER_HOST"); strings.HasPrefix(h, "unix://") {
		return strings.TrimPrefix(h, "unix://")
	}
	for _, p := range []string{"/var/run/docker.sock", "/run/docker.sock", "/run/podman/podman.sock"} {
		if fi, err := os.Stat(p); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return p
		}
	}
	return ""
}

type dockerClient struct {
	socket string
	http   *http.Client
}

func newDockerClient(socket string) *dockerClient {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
		MaxIdleConns:    containerStatsWorkers,
		IdleConnTimeout: 30 * time.Second,
	}
	return &dockerClient{socket: socket, http: &http.Client{Transport: transport, Timeout: 20 * time.Second}}
}

func (d *dockerClient) getJSON(path string, out interface{}) error {
	resp, err := d.http.Get("http://docker" + path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		return fmt.Errorf("docker API %s returned %d: %s", path, resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	// don't oom
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

type apiPort struct {
	IP          string `json:"IP"`
	PrivatePort int    `json:"PrivatePort"`
	PublicPort  int    `json:"PublicPort"`
	Type        string `json:"Type"`
}

type apiContainer struct {
	ID      string    `json:"Id"`
	Names   []string  `json:"Names"`
	Image   string    `json:"Image"`
	State   string    `json:"State"`
	Status  string    `json:"Status"`
	Created int64     `json:"Created"`
	Ports   []apiPort `json:"Ports"`
}

type apiCPUStats struct {
	CPUUsage struct {
		TotalUsage uint64 `json:"total_usage"`
	} `json:"cpu_usage"`
	SystemUsage uint64 `json:"system_cpu_usage"`
}

type apiStats struct {
	CPUStats    apiCPUStats `json:"cpu_stats"`
	PreCPUStats apiCPUStats `json:"precpu_stats"`
	MemoryStats struct {
		Usage uint64            `json:"usage"`
		Limit uint64            `json:"limit"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	Networks map[string]struct {
		RxBytes uint64 `json:"rx_bytes"`
		TxBytes uint64 `json:"tx_bytes"`
	} `json:"networks"`
}

func containerCPUPercent(s apiStats) *float64 {
	cpuDelta := float64(s.CPUStats.CPUUsage.TotalUsage) - float64(s.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(s.CPUStats.SystemUsage) - float64(s.PreCPUStats.SystemUsage)
	if sysDelta <= 0 || cpuDelta < 0 || s.PreCPUStats.SystemUsage == 0 {
		return nil
	}
	v := cpuDelta / sysDelta * 100
	if v > 100 {
		v = 100
	}
	return &v
}

func containerMemoryUsed(s apiStats) *uint64 {
	if s.MemoryStats.Usage == 0 {
		return nil
	}
	used := s.MemoryStats.Usage
	cache, ok := s.MemoryStats.Stats["inactive_file"] // cgroup v2
	if !ok {
		cache = s.MemoryStats.Stats["total_inactive_file"] // cgroup v1
	}
	if cache < used {
		used -= cache
	}
	return &used
}

func formatPorts(ports []apiPort) string {
	seen := map[string]bool{}
	var out []string
	for _, p := range ports {
		proto := p.Type
		if proto == "" {
			proto = "tcp"
		}
		var s string
		if p.PublicPort > 0 {
			s = fmt.Sprintf("%d->%d/%s", p.PublicPort, p.PrivatePort, proto)
		} else {
			s = fmt.Sprintf("%d/%s", p.PrivatePort, proto)
		}
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}

func healthFromStatus(status string) string {
	switch {
	case strings.Contains(status, "(unhealthy)"):
		return "unhealthy"
	case strings.Contains(status, "(healthy)"):
		return "healthy"
	case strings.Contains(status, "(health: starting)"):
		return "starting"
	}
	return ""
}

func describeDockerError(socket string, err error) string {
	if errors.Is(err, syscall.EACCES) || errors.Is(err, os.ErrPermission) || strings.Contains(err.Error(), "permission denied") {
		return fmt.Sprintf("permission denied on %s: grant the agent access to the docker group (see lyrdy.co/serveragent)", socket)
	}
	msg := err.Error()
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}

func collectContainers(netTrack *containerNetTracker) containersSection {
	socket := dockerSocketPath()
	if socket == "" {
		return containersSection{Available: false, Error: "no Docker or Podman socket found"}
	}
	runtimeName := "docker"
	if strings.Contains(socket, "podman") {
		runtimeName = "podman"
	}

	client := newDockerClient(socket)
	defer client.http.CloseIdleConnections()

	var list []apiContainer
	if err := client.getJSON("/containers/json?all=1", &list); err != nil {
		return containersSection{Available: false, Runtime: runtimeName, Error: describeDockerError(socket, err)}
	}
	if len(list) > maxContainers {
		list = list[:maxContainers]
	}

	items := make([]containerInfo, len(list))
	for i, c := range list {
		name := c.ID
		if len(c.Names) > 0 {
			name = strings.TrimPrefix(c.Names[0], "/")
		}
		id := c.ID
		if len(id) > 12 {
			id = id[:12]
		}
		items[i] = containerInfo{
			ID:        id,
			Name:      name,
			Image:     c.Image,
			State:     c.State,
			Status:    c.Status,
			Health:    healthFromStatus(c.Status),
			CreatedAt: c.Created,
			Ports:     formatPorts(c.Ports),
		}
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < containerStatsWorkers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				var s apiStats
				if err := client.getJSON("/containers/"+url.PathEscape(list[i].ID)+"/stats?stream=false", &s); err != nil {
					continue
				}
				items[i].CpuPercent = containerCPUPercent(s)
				items[i].MemoryUsedBytes = containerMemoryUsed(s)
				if s.MemoryStats.Limit > 0 {
					limit := s.MemoryStats.Limit
					items[i].MemoryLimitBytes = &limit
				}
				if len(s.Networks) > 0 {
					var rx, tx uint64
					for _, n := range s.Networks {
						rx += n.RxBytes
						tx += n.TxBytes
					}
					items[i].NetRxBytes, items[i].NetTxBytes = &rx, &tx
				}
			}
		}()
	}
	queued := 0
	for i, c := range list {
		if c.State != "running" || queued >= maxContainerStatsCalls {
			continue
		}
		queued++
		jobs <- i
	}
	close(jobs)
	wg.Wait()

	// don't l;ock
	now := time.Now()
	live := map[string]bool{}
	for i := range items {
		live[list[i].ID] = true
		if items[i].NetRxBytes != nil && items[i].NetTxBytes != nil {
			items[i].NetRxBytesPerSec, items[i].NetTxBytesPerSec = netTrack.rates(list[i].ID, *items[i].NetRxBytes, *items[i].NetTxBytes, now)
		}
	}
	netTrack.forget(live)

	return containersSection{Available: true, Runtime: runtimeName, Items: items}
}
