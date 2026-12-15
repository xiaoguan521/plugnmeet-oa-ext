package monitor

// HostSnapshot represents a point-in-time view of host system resources.
type HostSnapshot struct {
	Timestamp       int64       `json:"timestamp"`
	CPUPercent      float64     `json:"cpu_percent"`
	CPUCores        int         `json:"cpu_cores"`
	Load1           float64     `json:"load1"`
	Load5           float64     `json:"load5"`
	Load15          float64     `json:"load15"`
	MemTotalBytes   uint64      `json:"mem_total_bytes"`
	MemUsedBytes    uint64      `json:"mem_used_bytes"`
	MemAvailBytes   uint64      `json:"mem_avail_bytes"`
	MemPercent      float64     `json:"mem_percent"`
	SwapTotalBytes  uint64      `json:"swap_total_bytes"`
	SwapUsedBytes   uint64      `json:"swap_used_bytes"`
	SwapPercent     float64     `json:"swap_percent"`
	NetRxMbps       float64     `json:"net_rx_mbps"`
	NetTxMbps       float64     `json:"net_tx_mbps"`
	NetRxBytesTotal uint64      `json:"net_rx_bytes_total"`
	NetTxBytesTotal uint64      `json:"net_tx_bytes_total"`
	NetInterfaces   []string    `json:"net_interfaces,omitempty"`
	DiskPercent     float64     `json:"disk_percent"`
	Disks           []DiskUsage `json:"disks"`
	UptimeSec       uint64      `json:"uptime_sec"`
}

type DiskUsage struct {
	Label       string  `json:"label"`
	Path        string  `json:"path"`
	TotalBytes  uint64  `json:"total_bytes"`
	UsedBytes   uint64  `json:"used_bytes"`
	FreeBytes   uint64  `json:"free_bytes"`
	UsedPercent float64 `json:"used_percent"`
}

// HistoryPoint is a compact metric point stored in memory & Redis (10s interval, 24h retention).
type HistoryPoint struct {
	TS     int64   `json:"ts"`
	CPU    float64 `json:"cpu"`
	Mem    float64 `json:"mem"`
	RxMbps float64 `json:"rx_mbps"`
	TxMbps float64 `json:"tx_mbps"`
	Disk   float64 `json:"disk"`
	Load1  float64 `json:"load1"`
}

// ComponentStatus represents health and resource metrics of one PlugNmeet service component.
type ComponentStatus struct {
	Service        string  `json:"service"`
	ContainerName  string  `json:"container_name,omitempty"`
	Image          string  `json:"image,omitempty"`
	State          string  `json:"state"` // running | restarting | exited | degraded | healthy | unhealthy | unknown
	StatusText     string  `json:"status_text,omitempty"`
	UptimeSec      int64   `json:"uptime_sec"`
	RestartCount   int     `json:"restart_count"`
	CPUPercent     float64 `json:"cpu_percent"`
	MemUsedBytes   uint64  `json:"mem_used_bytes"`
	MemLimitBytes  uint64  `json:"mem_limit_bytes,omitempty"`
	NetRxBytes     uint64  `json:"net_rx_bytes,omitempty"`
	NetTxBytes     uint64  `json:"net_tx_bytes,omitempty"`
	HasStats       bool    `json:"has_stats"`
	ProbeOK        *bool   `json:"probe_ok,omitempty"`
	ProbeLatencyMs int64   `json:"probe_latency_ms,omitempty"`
	ProbeDetail    string  `json:"probe_detail,omitempty"`
}

type Capabilities struct {
	HostProcMounted bool `json:"host_proc_mounted"`
	HostDataMounted bool `json:"host_data_mounted"`
	DockerConnected bool `json:"docker_connected"`
}

type SelfRuntime struct {
	Goroutines    int     `json:"goroutines"`
	HeapAllocMB   float64 `json:"heap_alloc_mb"`
	SysMemMB      float64 `json:"sys_mem_mb"`
	UptimeSec     int64   `json:"uptime_sec"`
	HistoryPoints int     `json:"history_points"`
}

type Overview struct {
	CollectedAt  int64             `json:"collected_at"`
	Capabilities Capabilities      `json:"capabilities"`
	Host         HostSnapshot      `json:"host"`
	Components   []ComponentStatus `json:"components"`
	Self         SelfRuntime       `json:"self"`
}
