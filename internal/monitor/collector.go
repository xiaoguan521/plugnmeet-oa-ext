package monitor

import (
	"context"
	"encoding/json"
	"log"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

const (
	defaultHostInterval      = 10 * time.Second
	defaultComponentInterval = 15 * time.Second
	maxHistoryPoints         = 8640 // 24h at 10s interval
	maxReturnedPoints        = 144
	defaultRedisHistoryKey   = "oa_ext:monitor:history"
)

type Options struct {
	PNMInternalURL    string
	RedisClient       *redis.Client
	RedisHistoryKey   string
	ProcRoot          string
	DataPath          string
	RootfsPath        string
	DockerSocketPath  string
	HostInterval      time.Duration
	ComponentInterval time.Duration
}

type HistorySummary struct {
	PeakCPU    float64 `json:"peak_cpu"`
	AvgCPU     float64 `json:"avg_cpu"`
	PeakMem    float64 `json:"peak_mem"`
	PeakRxMbps float64 `json:"peak_rx_mbps"`
	PeakTxMbps float64 `json:"peak_tx_mbps"`
	PeakDisk   float64 `json:"peak_disk"`
}

type HistoryResponse struct {
	Range   string         `json:"range"`
	Points  []HistoryPoint `json:"points"`
	Summary HistorySummary `json:"summary"`
}

type Collector struct {
	hostSampler       *hostSampler
	docker            *dockerClient
	prober            *prober
	redisClient       *redis.Client
	redisHistoryKey   string
	hostInterval      time.Duration
	componentInterval time.Duration
	startedAt         time.Time

	mu              sync.RWMutex
	latestHost      HostSnapshot
	latestComps     []ComponentStatus
	dockerConnected bool
	collectedAt     int64
	history         []HistoryPoint

	stopOnce sync.Once
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

func NewCollector(opts Options) *Collector {
	now := time.Now().UTC()
	hostInt := opts.HostInterval
	if hostInt <= 0 {
		hostInt = defaultHostInterval
	}
	compInt := opts.ComponentInterval
	if compInt <= 0 {
		compInt = defaultComponentInterval
	}
	histKey := strings.TrimSpace(opts.RedisHistoryKey)
	if histKey == "" {
		histKey = defaultRedisHistoryKey
	}
	return &Collector{
		hostSampler:       newHostSampler(opts.ProcRoot, opts.DataPath, opts.RootfsPath),
		docker:            newDockerClient(opts.DockerSocketPath),
		prober:            newProber(opts.PNMInternalURL, opts.RedisClient, now),
		redisClient:       opts.RedisClient,
		redisHistoryKey:   histKey,
		hostInterval:      hostInt,
		componentInterval: compInt,
		startedAt:         now,
		history:           make([]HistoryPoint, 0, 256),
	}
}

// Start launches background host & component sampling goroutines.
func (c *Collector) Start(parentCtx context.Context) {
	ctx, cancel := context.WithCancel(parentCtx)
	c.cancel = cancel

	c.loadHistoryFromRedis(ctx)
	// Take an initial baseline so the very first recorded sample has real CPU & net deltas.
	baseline := c.hostSampler.sample(time.Now().UTC())
	c.mu.Lock()
	c.latestHost = baseline
	c.collectedAt = baseline.Timestamp
	c.mu.Unlock()

	c.wg.Add(2)
	go c.runHostLoop(ctx)
	go c.runComponentLoop(ctx)
}

func (c *Collector) Stop() {
	c.stopOnce.Do(func() {
		if c.cancel != nil {
			c.cancel()
		}
		c.wg.Wait()
	})
}

func (c *Collector) runHostLoop(ctx context.Context) {
	defer c.wg.Done()

	// Warm up real delta after 1 second so the dashboard has live CPU & bandwidth immediately.
	select {
	case <-ctx.Done():
		return
	case <-time.After(1 * time.Second):
		c.collectHostPoint(ctx)
	}

	ticker := time.NewTicker(c.hostInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.collectHostPoint(ctx)
		}
	}
}

func (c *Collector) runComponentLoop(ctx context.Context) {
	defer c.wg.Done()

	c.collectComponents(ctx)

	ticker := time.NewTicker(c.componentInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.collectComponents(ctx)
		}
	}
}

func (c *Collector) collectHostPoint(ctx context.Context) {
	now := time.Now().UTC()
	snap := c.hostSampler.sample(now)
	pt := HistoryPoint{
		TS:     snap.Timestamp,
		CPU:    snap.CPUPercent,
		Mem:    snap.MemPercent,
		RxMbps: snap.NetRxMbps,
		TxMbps: snap.NetTxMbps,
		Disk:   snap.DiskPercent,
		Load1:  snap.Load1,
	}

	c.mu.Lock()
	c.latestHost = snap
	c.collectedAt = snap.Timestamp
	c.history = append(c.history, pt)
	if len(c.history) > maxHistoryPoints {
		c.history = c.history[len(c.history)-maxHistoryPoints:]
	}
	c.mu.Unlock()

	c.persistPointToRedis(ctx, pt)
}

func (c *Collector) collectComponents(ctx context.Context) {
	now := time.Now().UTC()
	dockerComps, dockerOK := c.docker.fetchComponents(ctx, now)
	probes := c.prober.probeAll(ctx)

	var merged []ComponentStatus
	if dockerOK && len(dockerComps) > 0 {
		merged = dockerComps
		bySvc := make(map[string]int, len(merged))
		for i := range merged {
			bySvc[merged[i].Service] = i
		}
		for svc, pr := range probes {
			okVal := pr.ok
			if idx, exists := bySvc[svc]; exists {
				merged[idx].ProbeOK = &okVal
				merged[idx].ProbeLatencyMs = pr.latencyMs
				merged[idx].ProbeDetail = pr.detail
			} else {
				state := "healthy"
				if !pr.ok {
					state = "unhealthy"
				}
				merged = append(merged, ComponentStatus{
					Service:        svc,
					State:          state,
					StatusText:     "协议探活",
					ProbeOK:        &okVal,
					ProbeLatencyMs: pr.latencyMs,
					ProbeDetail:    pr.detail,
				})
			}
		}
	} else {
		merged = make([]ComponentStatus, 0, len(probes))
		for svc, pr := range probes {
			okVal := pr.ok
			state := "healthy"
			statusText := "探活正常"
			if !pr.ok {
				state = "unhealthy"
				statusText = "探活异常"
			}
			var uptimeSec int64
			if svc == "plugnmeet-oa-ext" {
				uptimeSec = int64(now.Sub(c.startedAt).Seconds())
			}
			merged = append(merged, ComponentStatus{
				Service:        svc,
				State:          state,
				StatusText:     statusText,
				UptimeSec:      uptimeSec,
				ProbeOK:        &okVal,
				ProbeLatencyMs: pr.latencyMs,
				ProbeDetail:    pr.detail,
			})
		}
	}
	sortComponents(merged)

	c.mu.Lock()
	c.latestComps = merged
	c.dockerConnected = dockerOK
	if c.collectedAt == 0 {
		c.collectedAt = now.Unix()
	}
	c.mu.Unlock()
}

func (c *Collector) loadHistoryFromRedis(ctx context.Context) {
	if c.redisClient == nil {
		return
	}
	rCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	rawList, err := c.redisClient.LRange(rCtx, c.redisHistoryKey, -maxHistoryPoints, -1).Result()
	if err != nil || len(rawList) == 0 {
		return
	}
	cutoff := time.Now().UTC().Add(-24 * time.Hour).Unix()
	restored := make([]HistoryPoint, 0, len(rawList))
	for _, item := range rawList {
		var pt HistoryPoint
		if err := json.Unmarshal([]byte(item), &pt); err != nil {
			continue
		}
		if pt.TS >= cutoff {
			restored = append(restored, pt)
		}
	}
	if len(restored) > 0 {
		c.mu.Lock()
		c.history = restored
		c.mu.Unlock()
	}
}

func (c *Collector) persistPointToRedis(ctx context.Context, pt HistoryPoint) {
	if c.redisClient == nil {
		return
	}
	raw, err := json.Marshal(pt)
	if err != nil {
		return
	}
	rCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()

	pipe := c.redisClient.Pipeline()
	pipe.RPush(rCtx, c.redisHistoryKey, raw)
	pipe.LTrim(rCtx, c.redisHistoryKey, -maxHistoryPoints, -1)
	pipe.Expire(rCtx, c.redisHistoryKey, 48*time.Hour)
	if _, err := pipe.Exec(rCtx); err != nil && ctx.Err() == nil {
		log.Printf("[monitor] persist history point to redis failed: %v", err)
	}
}

func (c *Collector) Overview() Overview {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	c.mu.RLock()
	host := c.latestHost
	comps := make([]ComponentStatus, len(c.latestComps))
	copy(comps, c.latestComps)
	dockerOK := c.dockerConnected
	collectedAt := c.collectedAt
	histLen := len(c.history)
	c.mu.RUnlock()

	if host.Disks == nil {
		host.Disks = []DiskUsage{}
	}

	return Overview{
		CollectedAt: collectedAt,
		Capabilities: Capabilities{
			HostProcMounted: c.hostSampler.hostProcOK,
			HostDataMounted: c.hostSampler.hostDataOK,
			DockerConnected: dockerOK,
		},
		Host:       host,
		Components: comps,
		Self: SelfRuntime{
			Goroutines:    runtime.NumGoroutine(),
			HeapAllocMB:   roundTo(float64(ms.HeapAlloc)/(1024*1024), 1),
			SysMemMB:      roundTo(float64(ms.Sys)/(1024*1024), 1),
			UptimeSec:     int64(time.Since(c.startedAt).Seconds()),
			HistoryPoints: histLen,
		},
	}
}

func parseHistoryRange(raw string) (string, time.Duration) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "15m":
		return "15m", 15 * time.Minute
	case "6h":
		return "6h", 6 * time.Hour
	case "24h":
		return "24h", 24 * time.Hour
	default:
		return "1h", 1 * time.Hour
	}
}

func (c *Collector) QueryHistory(rangeStr string) HistoryResponse {
	normRange, window := parseHistoryRange(rangeStr)
	cutoff := time.Now().UTC().Add(-window).Unix()

	c.mu.RLock()
	filtered := make([]HistoryPoint, 0, len(c.history))
	for _, pt := range c.history {
		if pt.TS >= cutoff {
			filtered = append(filtered, pt)
		}
	}
	c.mu.RUnlock()

	var summary HistorySummary
	if len(filtered) > 0 {
		var sumCPU float64
		for _, pt := range filtered {
			sumCPU += pt.CPU
			if pt.CPU > summary.PeakCPU {
				summary.PeakCPU = pt.CPU
			}
			if pt.Mem > summary.PeakMem {
				summary.PeakMem = pt.Mem
			}
			if pt.RxMbps > summary.PeakRxMbps {
				summary.PeakRxMbps = pt.RxMbps
			}
			if pt.TxMbps > summary.PeakTxMbps {
				summary.PeakTxMbps = pt.TxMbps
			}
			if pt.Disk > summary.PeakDisk {
				summary.PeakDisk = pt.Disk
			}
		}
		summary.AvgCPU = roundTo(sumCPU/float64(len(filtered)), 1)
		summary.PeakCPU = roundTo(summary.PeakCPU, 1)
		summary.PeakMem = roundTo(summary.PeakMem, 1)
		summary.PeakRxMbps = roundTo(summary.PeakRxMbps, 2)
		summary.PeakTxMbps = roundTo(summary.PeakTxMbps, 2)
		summary.PeakDisk = roundTo(summary.PeakDisk, 1)
	}

	points := downsampleHistory(filtered, maxReturnedPoints)
	return HistoryResponse{
		Range:   normRange,
		Points:  points,
		Summary: summary,
	}
}

func downsampleHistory(in []HistoryPoint, maxPoints int) []HistoryPoint {
	n := len(in)
	if n == 0 {
		return []HistoryPoint{}
	}
	if maxPoints <= 0 || n <= maxPoints {
		out := make([]HistoryPoint, n)
		copy(out, in)
		return out
	}

	out := make([]HistoryPoint, 0, maxPoints)
	bucketSize := float64(n) / float64(maxPoints)
	for i := 0; i < maxPoints; i++ {
		start := int(float64(i) * bucketSize)
		end := int(float64(i+1) * bucketSize)
		if end <= start {
			end = start + 1
		}
		if end > n {
			end = n
		}
		slice := in[start:end]
		var sumCPU, sumMem, sumRx, sumTx, sumDisk, sumLoad float64
		for _, p := range slice {
			sumCPU += p.CPU
			sumMem += p.Mem
			sumRx += p.RxMbps
			sumTx += p.TxMbps
			sumDisk += p.Disk
			sumLoad += p.Load1
		}
		cnt := float64(len(slice))
		out = append(out, HistoryPoint{
			TS:     slice[len(slice)-1].TS,
			CPU:    roundTo(sumCPU/cnt, 1),
			Mem:    roundTo(sumMem/cnt, 1),
			RxMbps: roundTo(sumRx/cnt, 2),
			TxMbps: roundTo(sumTx/cnt, 2),
			Disk:   roundTo(sumDisk/cnt, 1),
			Load1:  roundTo(sumLoad/cnt, 2),
		})
	}
	return out
}
