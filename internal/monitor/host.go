package monitor

import (
	"bufio"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"
)

type cpuTimes struct {
	total uint64
	idle  uint64
}

type netSample struct {
	ts      time.Time
	rxBytes uint64
	txBytes uint64
}

type hostSampler struct {
	procRoot     string
	dataPath     string
	rootfsPath   string
	hostProcOK   bool
	hostDataOK   bool
	prevCPU      *cpuTimes
	prevNet      *netSample
	lastNetRx    float64
	lastNetTx    float64
}

func newHostSampler(procRoot, dataPath, rootfsPath string) *hostSampler {
	hs := &hostSampler{
		procRoot:   procRoot,
		dataPath:   dataPath,
		rootfsPath: rootfsPath,
	}
	if hs.procRoot == "" {
		if dirExists("/host/proc") {
			hs.procRoot = "/host/proc"
			hs.hostProcOK = true
		} else {
			hs.procRoot = "/proc"
		}
	} else if dirExists(hs.procRoot) {
		hs.hostProcOK = hs.procRoot != "/proc"
	}
	if hs.dataPath == "" {
		if dirExists("/host/data") {
			hs.dataPath = "/host/data"
			hs.hostDataOK = true
		}
	} else if dirExists(hs.dataPath) {
		hs.hostDataOK = true
	}
	if hs.rootfsPath == "" {
		if dirExists("/host/rootfs") {
			hs.rootfsPath = "/host/rootfs"
		} else {
			hs.rootfsPath = "/"
		}
	}
	return hs
}

func dirExists(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func (s *hostSampler) sample(now time.Time) HostSnapshot {
	snap := HostSnapshot{
		Timestamp: now.UTC().Unix(),
		CPUCores:  runtime.NumCPU(),
	}

	if ct, cores, err := readProcStat(filepath.Join(s.procRoot, "stat")); err == nil {
		if cores > 0 {
			snap.CPUCores = cores
		}
		if s.prevCPU != nil && ct.total > s.prevCPU.total {
			deltaTotal := float64(ct.total - s.prevCPU.total)
			var deltaIdle float64
			if ct.idle >= s.prevCPU.idle {
				deltaIdle = float64(ct.idle - s.prevCPU.idle)
			}
			usage := (1.0 - deltaIdle/deltaTotal) * 100.0
			snap.CPUPercent = clampRound(usage, 0, 100, 1)
		}
		s.prevCPU = &ct
	}

	if l1, l5, l15, err := readProcLoadAvg(filepath.Join(s.procRoot, "loadavg")); err == nil {
		snap.Load1 = roundTo(l1, 2)
		snap.Load5 = roundTo(l5, 2)
		snap.Load15 = roundTo(l15, 2)
	}

	if mem, err := readProcMemInfo(filepath.Join(s.procRoot, "meminfo")); err == nil {
		snap.MemTotalBytes = mem.total
		snap.MemAvailBytes = mem.avail
		snap.MemUsedBytes = mem.used
		if mem.total > 0 {
			snap.MemPercent = clampRound(float64(mem.used)/float64(mem.total)*100.0, 0, 100, 1)
		}
		snap.SwapTotalBytes = mem.swapTotal
		snap.SwapUsedBytes = mem.swapUsed
		if mem.swapTotal > 0 {
			snap.SwapPercent = clampRound(float64(mem.swapUsed)/float64(mem.swapTotal)*100.0, 0, 100, 1)
		}
	}

	if up, err := readProcUptime(filepath.Join(s.procRoot, "uptime")); err == nil {
		snap.UptimeSec = up
	}

	netDevPath := filepath.Join(s.procRoot, "net", "dev")
	if s.hostProcOK {
		// In a non-host-network container, /host/proc/net resolves to self/net (container namespace).
		// PID 1 lives in the host root network namespace, so /host/proc/1/net/dev reflects real NIC traffic.
		pid1NetDev := filepath.Join(s.procRoot, "1", "net", "dev")
		if _, err := os.Stat(pid1NetDev); err == nil {
			netDevPath = pid1NetDev
		}
	}
	if rx, tx, ifaces, err := readProcNetDev(netDevPath); err == nil {
		snap.NetRxBytesTotal = rx
		snap.NetTxBytesTotal = tx
		snap.NetInterfaces = ifaces
		if s.prevNet != nil {
			elapsed := now.Sub(s.prevNet.ts).Seconds()
			if elapsed > 0.2 {
				var dRx, dTx uint64
				if rx >= s.prevNet.rxBytes {
					dRx = rx - s.prevNet.rxBytes
				}
				if tx >= s.prevNet.txBytes {
					dTx = tx - s.prevNet.txBytes
				}
				s.lastNetRx = roundTo(float64(dRx)*8.0/elapsed/1_000_000.0, 2)
				s.lastNetTx = roundTo(float64(dTx)*8.0/elapsed/1_000_000.0, 2)
			}
		}
		s.prevNet = &netSample{ts: now, rxBytes: rx, txBytes: tx}
		snap.NetRxMbps = s.lastNetRx
		snap.NetTxMbps = s.lastNetTx
	}

	snap.Disks = s.sampleDisks()
	if len(snap.Disks) > 0 {
		// Headline disk usage tracks the data/recordings partition first (most critical for cloud recordings).
		snap.DiskPercent = snap.Disks[0].UsedPercent
	}

	return snap
}

func (s *hostSampler) sampleDisks() []DiskUsage {
	type target struct {
		label       string
		path        string
		displayPath string
	}
	var targets []target
	if s.dataPath != "" && dirExists(s.dataPath) {
		targets = append(targets, target{label: "录像与数据盘", path: s.dataPath, displayPath: "/opt/plugnmeet"})
	}
	if s.rootfsPath != "" && dirExists(s.rootfsPath) {
		display := "/"
		if s.rootfsPath != "/" && s.rootfsPath != "/host/rootfs" {
			display = s.rootfsPath
		}
		targets = append(targets, target{label: "系统根分区", path: s.rootfsPath, displayPath: display})
	}

	seenFS := make(map[string]struct{}, len(targets))
	out := make([]DiskUsage, 0, len(targets))
	for _, t := range targets {
		st, err := statDiskPath(t.path)
		if err != nil || st == nil || st.total == 0 {
			continue
		}
		if _, dup := seenFS[st.fsid]; dup {
			continue
		}
		seenFS[st.fsid] = struct{}{}
		usedPct := clampRound(float64(st.used)/float64(st.total)*100.0, 0, 100, 1)
		out = append(out, DiskUsage{
			Label:       t.label,
			Path:        t.displayPath,
			TotalBytes:  st.total,
			UsedBytes:   st.used,
			FreeBytes:   st.free,
			UsedPercent: usedPct,
		})
	}
	return out
}

func readProcStat(path string) (cpuTimes, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return cpuTimes{}, 0, err
	}
	defer f.Close()

	var agg cpuTimes
	var cores int
	foundAgg := false
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "cpu ") {
			fields := strings.Fields(line)
			if len(fields) >= 5 {
				var total, idle uint64
				for i := 1; i < len(fields); i++ {
					v, perr := strconv.ParseUint(fields[i], 10, 64)
					if perr != nil {
						continue
					}
					total += v
					// field 4 is idle, field 5 is iowait
					if i == 4 || i == 5 {
						idle += v
					}
				}
				agg = cpuTimes{total: total, idle: idle}
				foundAgg = true
			}
		} else if len(line) > 3 && strings.HasPrefix(line, "cpu") && line[3] >= '0' && line[3] <= '9' {
			cores++
		}
	}
	if !foundAgg {
		return cpuTimes{}, cores, os.ErrNotExist
	}
	return agg, cores, sc.Err()
}

func readProcLoadAvg(path string) (float64, float64, float64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, 0, 0, err
	}
	fields := strings.Fields(string(b))
	if len(fields) < 3 {
		return 0, 0, 0, os.ErrInvalid
	}
	l1, err1 := strconv.ParseFloat(fields[0], 64)
	l5, err2 := strconv.ParseFloat(fields[1], 64)
	l15, err3 := strconv.ParseFloat(fields[2], 64)
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, os.ErrInvalid
	}
	return l1, l5, l15, nil
}

type memStats struct {
	total     uint64
	avail     uint64
	used      uint64
	swapTotal uint64
	swapUsed  uint64
}

func readProcMemInfo(path string) (memStats, error) {
	f, err := os.Open(path)
	if err != nil {
		return memStats{}, err
	}
	defer f.Close()

	vals := make(map[string]uint64, 16)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		fields := strings.Fields(line[colon+1:])
		if len(fields) == 0 {
			continue
		}
		kb, perr := strconv.ParseUint(fields[0], 10, 64)
		if perr != nil {
			continue
		}
		vals[key] = kb * 1024
	}
	if err := sc.Err(); err != nil {
		return memStats{}, err
	}

	total := vals["MemTotal"]
	avail, hasAvail := vals["MemAvailable"]
	if !hasAvail {
		avail = vals["MemFree"] + vals["Buffers"] + vals["Cached"]
	}
	if avail > total {
		avail = total
	}
	used := total - avail

	swapTotal := vals["SwapTotal"]
	swapFree := vals["SwapFree"]
	var swapUsed uint64
	if swapTotal >= swapFree {
		swapUsed = swapTotal - swapFree
	}
	return memStats{
		total:     total,
		avail:     avail,
		used:      used,
		swapTotal: swapTotal,
		swapUsed:  swapUsed,
	}, nil
}

func readProcUptime(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0, os.ErrInvalid
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil || v < 0 {
		return 0, os.ErrInvalid
	}
	return uint64(v), nil
}

func isVirtualNetIface(name string) bool {
	if name == "" || name == "lo" {
		return true
	}
	for _, prefix := range []string{
		"docker", "br-", "veth", "virbr", "tun", "tap",
		"tailscale", "wg", "cali", "flannel", "cni", "kube", "podman",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

func readProcNetDev(path string) (uint64, uint64, []string, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, nil, err
	}
	defer f.Close()

	var totalRx, totalTx uint64
	var ifaces []string
	var fallbackRx, fallbackTx uint64
	var fallbackIfaces []string

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		iface := strings.TrimSpace(line[:colon])
		fields := strings.Fields(line[colon+1:])
		if len(fields) < 10 {
			continue
		}
		rx, err1 := strconv.ParseUint(fields[0], 10, 64)
		tx, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		if iface != "lo" {
			fallbackRx += rx
			fallbackTx += tx
			fallbackIfaces = append(fallbackIfaces, iface)
		}
		if isVirtualNetIface(iface) {
			continue
		}
		totalRx += rx
		totalTx += tx
		ifaces = append(ifaces, iface)
	}
	if err := sc.Err(); err != nil {
		return 0, 0, nil, err
	}
	if len(ifaces) == 0 && len(fallbackIfaces) > 0 {
		sort.Strings(fallbackIfaces)
		return fallbackRx, fallbackTx, fallbackIfaces, nil
	}
	sort.Strings(ifaces)
	return totalRx, totalTx, ifaces, nil
}

func roundTo(v float64, decimals int) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	pow := math.Pow(10, float64(decimals))
	return math.Round(v*pow) / pow
}

func clampRound(v, minV, maxV float64, decimals int) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return minV
	}
	if v < minV {
		v = minV
	}
	if v > maxV {
		v = maxV
	}
	return roundTo(v, decimals)
}
