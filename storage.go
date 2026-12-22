package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)


const (
	maxFilesystems  = 64
	maxDisks        = 128
	maxRaidArrays   = 64
	maxPools        = 32
	maxSmartFiles   = 128
	maxSmartFileLen = 2 << 20
)

func smartDir() string {
	if p := strings.TrimSpace(os.Getenv("LAYEREDY_SMART_DIR")); p != "" {
		return p
	}
	return "/var/lib/layeredy-server-agent/smart"
}

type filesystemInfo struct {
	Device     string `json:"device"`
	Drive      string `json:"drive,omitempty"`
	Mount      string `json:"mount"`
	FsType     string `json:"fsType"`
	TotalBytes uint64 `json:"totalBytes"`
	UsedBytes  uint64 `json:"usedBytes"`
	AvailBytes uint64 `json:"availBytes"`
}

type smartAttrs struct {
	Passed              *bool    `json:"passed"`
	Standby             bool     `json:"standby,omitempty"`
	TempC               *float64 `json:"tempC"`
	PowerOnHours        *uint64  `json:"powerOnHours"`
	PowerCycles         *uint64  `json:"powerCycles"`
	Reallocated         *uint64  `json:"reallocatedSectors"`
	Pending             *uint64  `json:"pendingSectors"`
	OfflineUncorrect    *uint64  `json:"offlineUncorrectable"`
	CrcErrors           *uint64  `json:"crcErrors"`
	WearPercentUsed     *float64 `json:"wearPercentUsed"`
	AvailableSpare      *float64 `json:"availableSpare"`
	AvailableSpareThres *float64 `json:"availableSpareThreshold"`
	MediaErrors         *uint64  `json:"mediaErrors"`
	CriticalWarning     *uint64  `json:"criticalWarning"`
	UnsafeShutdowns     *uint64  `json:"unsafeShutdowns"`
	GrownDefects        *uint64  `json:"grownDefects"`
	FailingAttributes   []string `json:"failingAttributes,omitempty"`
	Error               string   `json:"error,omitempty"`
}

type driveInfo struct {
	Name       string      `json:"name"`
	Model      string      `json:"model,omitempty"`
	Serial     string      `json:"serial,omitempty"`
	Firmware   string      `json:"firmware,omitempty"`
	SizeBytes  *uint64     `json:"sizeBytes"`
	Rotational *bool       `json:"rotational"`
	RPM        *uint64     `json:"rpm"`
	Transport  string      `json:"transport,omitempty"`
	Smart      *smartAttrs `json:"smart"`
}

type raidArray struct {
	Name           string   `json:"name"`
	Level          string   `json:"level,omitempty"`
	State          string   `json:"state"`
	SizeBytes      *uint64  `json:"sizeBytes"`
	DevicesTotal   *int     `json:"devicesTotal"`
	DevicesActive  *int     `json:"devicesActive"`
	Members        []string `json:"members"`
	FailedMembers  []string `json:"failedMembers"`
	SpareMembers   []string `json:"spareMembers"`
	SyncAction     string   `json:"syncAction,omitempty"`
	SyncPercent    *float64 `json:"syncPercent"`
	SyncFinishMins *float64 `json:"syncFinishMinutes"`
}

type zfsPool struct {
	Name        string   `json:"name"`
	Health      string   `json:"health"`
	SizeBytes   *uint64  `json:"sizeBytes"`
	AllocBytes  *uint64  `json:"allocBytes"`
	FreeBytes   *uint64  `json:"freeBytes"`
	FragPercent *float64 `json:"fragPercent"`
}

type smartStatus struct {
	Enabled     bool   `json:"enabled"`
	Error       string `json:"error,omitempty"`
	CollectedAt int64  `json:"collectedAt,omitempty"`
}

type storageSection struct {
	Available   bool             `json:"available"`
	Error       string           `json:"error,omitempty"`
	Filesystems []filesystemInfo `json:"filesystems"`
	Disks       []driveInfo      `json:"disks"`
	Raid        []raidArray      `json:"raid"`
	Pools       []zfsPool        `json:"pools"`
	Smart       smartStatus      `json:"smart"`
}


var realFsTypes = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true,
	"f2fs": true, "jfs": true, "reiserfs": true, "bcachefs": true, "vfat": true, "exfat": true,
	"ntfs": true, "ntfs3": true, "fuseblk": true, "nfs": true, "nfs4": true, "cifs": true, "smb3": true,
	"ceph": true, "glusterfs": true, "apfs": true, "hfs": true,
}

func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func mountFsTypes() map[string]string {
	out := map[string]string{}
	data, err := os.ReadFile("/proc/self/mounts")
	if err != nil {
		return out
	}
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		out[unescapeMount(f[1])] = f[2]
	}
	return out
}

var dfLineRe = regexp.MustCompile(`^(\S+)\s+(\d+)\s+(\d+)\s+(\d+)\s+\S+\s+(/.*)$`)

func parseDf(out string, fsTypes map[string]string) []filesystemInfo {
	byDevice := map[string]filesystemInfo{}
	var order []string
	for _, line := range strings.Split(out, "\n") {
		m := dfLineRe.FindStringSubmatch(strings.TrimRight(line, " "))
		if m == nil {
			continue
		}
		mount := m[5]
		fsType := fsTypes[mount]
		if !realFsTypes[fsType] {
			continue
		}
		total, _ := strconv.ParseUint(m[2], 10, 64)
		used, _ := strconv.ParseUint(m[3], 10, 64)
		avail, _ := strconv.ParseUint(m[4], 10, 64)
		if total == 0 {
			continue
		}
		fi := filesystemInfo{Device: m[1], Mount: mount, FsType: fsType, TotalBytes: total * 1024, UsedBytes: used * 1024, AvailBytes: avail * 1024}

		key := m[1]
		if fsType == "zfs" {
			key = mount 
		}
		if prev, ok := byDevice[key]; ok {
			if len(mount) < len(prev.Mount) {
				byDevice[key] = fi
			}
			continue
		}
		byDevice[key] = fi
		order = append(order, key)
	}
	var list []filesystemInfo
	for _, k := range order {
		list = append(list, byDevice[k])
		if len(list) >= maxFilesystems {
			break
		}
	}
	return list
}

func collectFilesystems() []filesystemInfo {
	fsTypes := mountFsTypes()
	out, _, err := runCommand(10*time.Second, "df", "-kPl")
	if err != nil && !errors.Is(err, errCommandTimeout) && strings.TrimSpace(out) == "" {
		out, _, _ = runCommand(10*time.Second, "df", "-kP")
	}
	return parseDf(out, fsTypes)
}


func skipBlockDevice(name string) bool {
	for _, p := range []string{"loop", "ram", "zram", "dm-", "md", "sr", "nbd", "fd", "zd", "rbd"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func collectBlockDevices() []driveInfo {
	entries, _ := filepath.Glob("/sys/block/*")
	sort.Strings(entries)
	var out []driveInfo
	for _, e := range entries {
		name := filepath.Base(e)
		if skipBlockDevice(name) {
			continue
		}
		d := driveInfo{Name: "/dev/" + name}
		if sectors := readUint(filepath.Join(e, "size")); sectors != nil {
			if *sectors == 0 {
				continue // dont read empty readers
			}
			b := *sectors * 512
			d.SizeBytes = &b
		}
		if r := readTrim(filepath.Join(e, "queue", "rotational")); r != "" {
			rot := r == "1"
			d.Rotational = &rot
		}
		d.Model = readTrim(filepath.Join(e, "device", "model"))
		d.Serial = readTrim(filepath.Join(e, "device", "serial"))
		d.Firmware = readTrim(filepath.Join(e, "device", "firmware_rev"))
		if link, err := filepath.EvalSymlinks(e); err == nil {
			switch {
			case strings.HasPrefix(name, "nvme"):
				d.Transport = "nvme"
			case strings.Contains(link, "/usb"):
				d.Transport = "usb"
			case strings.Contains(link, "/ata"):
				d.Transport = "sata"
			case strings.Contains(link, "/virtio"):
				d.Transport = "virtio"
			}
		}
		out = append(out, d)
		if len(out) >= maxDisks {
			break
		}
	}
	return out
}


type smartctlJSON struct {
	Device struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Protocol string `json:"protocol"`
	} `json:"device"`
	ModelName    string `json:"model_name"`
	ScsiModel    string `json:"scsi_model_name"`
	SerialNumber string `json:"serial_number"`
	Firmware     string `json:"firmware_version"`
	UserCapacity struct {
		Bytes uint64 `json:"bytes"`
	} `json:"user_capacity"`
	RotationRate *uint64 `json:"rotation_rate"`
	SmartStatus  *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	Temperature *struct {
		Current *float64 `json:"current"`
	} `json:"temperature"`
	PowerOnTime *struct {
		Hours *uint64 `json:"hours"`
	} `json:"power_on_time"`
	PowerCycleCount *uint64 `json:"power_cycle_count"`
	AtaAttrs        *struct {
		Table []struct {
			ID         int    `json:"id"`
			Name       string `json:"name"`
			Value      int    `json:"value"`
			WhenFailed string `json:"when_failed"`
			Raw        struct {
				Value uint64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	Nvme *struct {
		CriticalWarning   *uint64  `json:"critical_warning"`
		AvailableSpare    *float64 `json:"available_spare"`
		AvailableSpareThr *float64 `json:"available_spare_threshold"`
		PercentageUsed    *float64 `json:"percentage_used"`
		MediaErrors       *uint64  `json:"media_errors"`
		UnsafeShutdowns   *uint64  `json:"unsafe_shutdowns"`
	} `json:"nvme_smart_health_information_log"`
	ScsiGrownDefects *uint64 `json:"scsi_grown_defect_list"`
	Smartctl         struct {
		ExitStatus int `json:"exit_status"`
		Messages   []struct {
			String   string `json:"string"`
			Severity string `json:"severity"`
		} `json:"messages"`
	} `json:"smartctl"`
}

func u64(v uint64) *uint64 { return &v }

func parseSmartctl(data []byte) (driveInfo, bool) {
	var s smartctlJSON
	if err := json.Unmarshal(data, &s); err != nil || s.Device.Name == "" {
		return driveInfo{}, false
	}
	d := driveInfo{Name: s.Device.Name, Model: s.ModelName, Serial: s.SerialNumber, Firmware: s.Firmware}
	if d.Model == "" {
		d.Model = s.ScsiModel
	}
	if s.Device.Type != "" && s.Device.Type != "sat" && s.Device.Type != "nvme" && s.Device.Type != "scsi" && s.Device.Type != "ata" {
		d.Name = s.Device.Name + " [" + s.Device.Type + "]"
	}
	if s.UserCapacity.Bytes > 0 {
		d.SizeBytes = u64(s.UserCapacity.Bytes)
	}
	if s.RotationRate != nil {
		rot := *s.RotationRate > 0
		d.Rotational = &rot
		if rot {
			d.RPM = s.RotationRate
		}
	}
	switch strings.ToLower(s.Device.Protocol) {
	case "nvme":
		d.Transport = "nvme"
	case "ata":
		d.Transport = "sata"
	case "scsi":
		d.Transport = "sas"
	}

	a := &smartAttrs{}
	for _, m := range s.Smartctl.Messages {
		up := strings.ToUpper(m.String)
		if strings.Contains(up, "STANDBY") || strings.Contains(up, "SLEEP") {
			a.Standby = true
		} else if m.Severity == "error" && a.Error == "" {
			a.Error = m.String
		}
	}
	if s.SmartStatus != nil {
		p := s.SmartStatus.Passed
		a.Passed = &p
	}
	if s.Temperature != nil {
		a.TempC = s.Temperature.Current
	}
	if s.PowerOnTime != nil {
		a.PowerOnHours = s.PowerOnTime.Hours
	}
	a.PowerCycles = s.PowerCycleCount
	a.GrownDefects = s.ScsiGrownDefects

	if s.AtaAttrs != nil {
		wearFrom := map[int]int{} // id is a normalised value
		for _, at := range s.AtaAttrs.Table {
			raw := at.Raw.Value
			switch at.ID {
			case 5:
				a.Reallocated = u64(raw)
			case 197:
				a.Pending = u64(raw)
			case 198:
				a.OfflineUncorrect = u64(raw)
			case 199:
				a.CrcErrors = u64(raw)
			case 177, 202, 231, 233:
				wearFrom[at.ID] = at.Value
			}
			if at.WhenFailed != "" && at.WhenFailed != "-" && len(a.FailingAttributes) < 16 {
				a.FailingAttributes = append(a.FailingAttributes, at.Name)
			}
		}
		// life left
		for _, id := range []int{231, 233, 177, 202} {
			if v, ok := wearFrom[id]; ok && v >= 0 && v <= 100 {
				used := float64(100 - v)
				a.WearPercentUsed = &used
				break
			}
		}
	}
	if s.Nvme != nil {
		a.CriticalWarning = s.Nvme.CriticalWarning
		a.AvailableSpare = s.Nvme.AvailableSpare
		a.AvailableSpareThres = s.Nvme.AvailableSpareThr
		a.WearPercentUsed = s.Nvme.PercentageUsed
		a.MediaErrors = s.Nvme.MediaErrors
		a.UnsafeShutdowns = s.Nvme.UnsafeShutdowns
	}
	d.Smart = a
	return d, true
}

func readSmartFiles(dir string) ([]driveInfo, smartStatus) {
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) == 0 {
		if _, statErr := os.Stat(dir); statErr != nil {
			return nil, smartStatus{Enabled: false, Error: "SMART collection is not set up on this server (see lyrdy.co/serveragent)"}
		}
		if _, statErr := os.Stat(filepath.Join(dir, ".no-smartctl")); statErr == nil {
			return nil, smartStatus{Enabled: false, Error: "smartctl is not installed: install the smartmontools package"}
		}
		return nil, smartStatus{Enabled: true, Error: "smartctl found no drives"}
	}
	sort.Strings(files)
	if len(files) > maxSmartFiles {
		files = files[:maxSmartFiles]
	}
	st := smartStatus{Enabled: true}
	var disks []driveInfo
	for _, path := range files {
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		fi, _ := f.Stat()
		data, _ := io.ReadAll(io.LimitReader(f, maxSmartFileLen))
		f.Close()
		if fi != nil && fi.ModTime().Unix() > st.CollectedAt {
			st.CollectedAt = fi.ModTime().Unix()
		}
		if d, ok := parseSmartctl(data); ok {
			disks = append(disks, d)
		}
	}
	if len(disks) == 0 {
		st.Error = "could not read SMART output"
	}
	return disks, st
}

var nvmeControllerRe = regexp.MustCompile(`^/dev/nvme\d+$`)

func mergeDisks(block []driveInfo, smart []driveInfo) []driveInfo {
	idx := map[string]int{}
	bySerial := map[string]int{}
	dupSerial := map[string]bool{}
	for i, d := range block {
		idx[d.Name] = i
		if d.Serial != "" {
			if _, seen := bySerial[d.Serial]; seen {
				dupSerial[d.Serial] = true
			}
			bySerial[d.Serial] = i
		}
	}
	matched := map[int]bool{}
	find := func(s driveInfo) (int, bool) {
		if i, ok := idx[s.Name]; ok {
			return i, true
		}
		if nvmeControllerRe.MatchString(s.Name) {
			if i, ok := idx[s.Name+"n1"]; ok && !matched[i] {
				return i, true
			}
		}
		if s.Serial != "" && !dupSerial[s.Serial] {
			if i, ok := bySerial[s.Serial]; ok && !matched[i] {
				return i, true
			}
		}
		return 0, false
	}
	for _, s := range smart {
		i, ok := find(s)
		if ok {
			matched[i] = true
		}
		if !ok {
			if len(block) < maxDisks {
				block = append(block, s)
			}
			continue
		}
		b := &block[i]
		b.Smart = s.Smart
		if s.Model != "" {
			b.Model = s.Model
		}
		if s.Serial != "" {
			b.Serial = s.Serial
		}
		if s.Firmware != "" {
			b.Firmware = s.Firmware
		}
		if s.RPM != nil {
			b.RPM = s.RPM
		}
		if s.Transport != "" && b.Transport == "" {
			b.Transport = s.Transport
		}
	}
	return block
}


var (
	mdHeadRe     = regexp.MustCompile(`^(md\S*)\s*:\s*(\S+)\s+(.*)$`)
	mdBlocksRe   = regexp.MustCompile(`^\s*(\d+)\s+blocks`)
	mdCountRe    = regexp.MustCompile(`\[(\d+)/(\d+)\]`)
	mdProgressRe = regexp.MustCompile(`(resync|recovery|reshape|check|repair)\s*=\s*([\d.]+)%`)
	mdFinishRe   = regexp.MustCompile(`finish=([\d.]+)min`)
	mdMemberRe   = regexp.MustCompile(`^([^\[\s]+)\[\d+\](\([A-Z]\))*$`)
	mdDelayedRe  = regexp.MustCompile(`(resync|recovery|reshape|check)\s*=\s*(DELAYED|PENDING)`)
)

func parseMdstat(data string) []raidArray {
	var out []raidArray
	var cur *raidArray
	flush := func() {
		if cur != nil && len(out) < maxRaidArrays {
			out = append(out, *cur)
		}
		cur = nil
	}
	for _, line := range strings.Split(data, "\n") {
		if m := mdHeadRe.FindStringSubmatch(line); m != nil {
			flush()
			cur = &raidArray{Name: m[1], State: m[2], Members: []string{}, FailedMembers: []string{}, SpareMembers: []string{}}
			for _, tok := range strings.Fields(m[3]) {
				if strings.HasPrefix(tok, "(") {
					cur.State += " " + strings.Trim(tok, "()")
					continue
				}
				if mm := mdMemberRe.FindStringSubmatch(tok); mm != nil {
					switch {
					case strings.Contains(tok, "(F)"):
						cur.FailedMembers = append(cur.FailedMembers, mm[1])
					case strings.Contains(tok, "(S)"):
						cur.SpareMembers = append(cur.SpareMembers, mm[1])
					default:
						cur.Members = append(cur.Members, mm[1])
					}
					continue
				}
				if cur.Level == "" {
					cur.Level = tok
				}
			}
			continue
		}
		if cur == nil {
			continue
		}
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if m := mdBlocksRe.FindStringSubmatch(line); m != nil {
			if v, err := strconv.ParseUint(m[1], 10, 64); err == nil {
				cur.SizeBytes = u64(v * 1024)
			}
		}
		if m := mdCountRe.FindStringSubmatch(line); m != nil {
			total, _ := strconv.Atoi(m[1])
			active, _ := strconv.Atoi(m[2])
			cur.DevicesTotal, cur.DevicesActive = &total, &active
		}
		if m := mdProgressRe.FindStringSubmatch(line); m != nil {
			cur.SyncAction = m[1]
			if v, err := strconv.ParseFloat(m[2], 64); err == nil {
				cur.SyncPercent = &v
			}
			if f := mdFinishRe.FindStringSubmatch(line); f != nil {
				if v, err := strconv.ParseFloat(f[1], 64); err == nil {
					cur.SyncFinishMins = &v
				}
			}
		} else if m := mdDelayedRe.FindStringSubmatch(line); m != nil {
			cur.SyncAction = m[1] + " pending"
		}
	}
	flush()
	return out
}


func parseZpoolList(out string) []zfsPool {
	var pools []zfsPool
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		f := strings.Split(line, "\t")
		if len(f) < 6 {
			continue
		}
		num := func(s string) *uint64 {
			v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
			if err != nil {
				return nil
			}
			return &v
		}
		p := zfsPool{Name: f[0], Health: f[5], SizeBytes: num(f[1]), AllocBytes: num(f[2]), FreeBytes: num(f[3])}
		if v, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(f[4]), "%"), 64); err == nil {
			p.FragPercent = &v
		}
		pools = append(pools, p)
		if len(pools) >= maxPools {
			break
		}
	}
	return pools
}

func collectZpools() []zfsPool {
	path, err := exec.LookPath("zpool")
	if err != nil {
		return nil
	}
	out, _, err := runCommand(15*time.Second, path, "list", "-H", "-p", "-o", "name,size,alloc,free,frag,health")
	if err != nil {
		return nil
	}
	return parseZpoolList(out)
}


func attachFilesystemDrives(filesystems []filesystemInfo, disks []driveInfo) {
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return
	}
	devices := make(map[string]string)
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 6 {
			devices[unescapeMount(fields[4])] = fields[2]
		}
	}
	names := make(map[string]bool)
	for _, disk := range disks {
		names[disk.Name] = true
	}
	for i := range filesystems {
		device := devices[filesystems[i].Mount]
		if device == "" {
			continue
		}
		block, err := filepath.EvalSymlinks(filepath.Join("/sys/dev/block", device))
		if err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(block, "partition")); err == nil {
			block = filepath.Dir(block)
		}
		name := "/dev/" + filepath.Base(block)
		if names[name] {
			filesystems[i].Drive = name
		}
	}
}

func collectStorage() storageSection {
	sec := storageSection{Available: true}
	sec.Filesystems = collectFilesystems()
	smartDisks, st := readSmartFiles(smartDir())
	sec.Smart = st
	sec.Disks = mergeDisks(collectBlockDevices(), smartDisks)
	attachFilesystemDrives(sec.Filesystems, sec.Disks)
	if f, err := os.Open("/proc/mdstat"); err == nil {
		data, _ := io.ReadAll(io.LimitReader(bufio.NewReader(f), 1<<20))
		f.Close()
		sec.Raid = parseMdstat(string(data))
	}
	sec.Pools = collectZpools()
	if sec.Filesystems == nil {
		sec.Filesystems = []filesystemInfo{}
	}
	if sec.Disks == nil {
		sec.Disks = []driveInfo{}
	}
	if sec.Raid == nil {
		sec.Raid = []raidArray{}
	}
	if sec.Pools == nil {
		sec.Pools = []zfsPool{}
	}
	if len(sec.Filesystems) == 0 && len(sec.Disks) == 0 {
		sec.Available = false
		sec.Error = "no filesystems or disks found"
	}
	return sec
}
