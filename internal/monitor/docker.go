package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const defaultDockerSocket = "/var/run/docker.sock"

var servicePriority = map[string]int{
	"livekit":            1,
	"coturn":             2,
	"plugnmeet-server":   3,
	"plugnmeet-recorder": 4,
	"plugnmeet-oa-ext":   5,
	"nginx":              6,
	"redis":              7,
	"mariadb":            8,
	"nats":               9,
}

type dockerClient struct {
	sockPath string
	baseURL  string
	http     *http.Client
}

func newDockerClient(sockPath string) *dockerClient {
	if sockPath == "" {
		sockPath = defaultDockerSocket
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sockPath)
		},
		MaxIdleConns:        8,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  false,
		ForceAttemptHTTP2:   false,
		MaxIdleConnsPerHost: 8,
	}
	return &dockerClient{
		sockPath: sockPath,
		baseURL:  "http://docker",
		http: &http.Client{
			Transport: transport,
			Timeout:   6 * time.Second,
		},
	}
}

func (d *dockerClient) available() bool {
	if d == nil {
		return false
	}
	if d.baseURL != "http://docker" {
		return true
	}
	st, err := os.Stat(d.sockPath)
	return err == nil && (st.Mode()&os.ModeSocket != 0 || !st.IsDir())
}

type dockerContainerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Image  string            `json:"Image"`
	State  string            `json:"State"`
	Status string            `json:"Status"`
	Labels map[string]string `json:"Labels"`
}

type dockerContainerInspect struct {
	RestartCount int `json:"RestartCount"`
	State        struct {
		Status    string `json:"Status"`
		StartedAt string `json:"StartedAt"`
		Health    *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
}

type dockerStatsPayload struct {
	CPUStats struct {
		CPUUsage struct {
			TotalUsage  uint64   `json:"total_usage"`
			PercpuUsage []uint64 `json:"percpu_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
		OnlineCPUs     uint64 `json:"online_cpus"`
	} `json:"cpu_stats"`
	PreCPUStats struct {
		CPUUsage struct {
			TotalUsage uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
		SystemCPUUsage uint64 `json:"system_cpu_usage"`
	} `json:"precpu_stats"`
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

func (d *dockerClient) getJSON(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.baseURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := d.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("docker API %s HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return json.Unmarshal(body, out)
}

func isExclusivePlugNmeetService(service string) bool {
	switch service {
	case "livekit", "coturn", "plugnmeet-server", "plugnmeet-recorder", "plugnmeet-oa-ext":
		return true
	default:
		return strings.HasPrefix(service, "plugnmeet")
	}
}

func isPlugNmeetContainer(c dockerContainerSummary) (string, bool) {
	project := strings.ToLower(strings.TrimSpace(c.Labels["com.docker.compose.project"]))
	service := strings.ToLower(strings.TrimSpace(c.Labels["com.docker.compose.service"]))
	name := ""
	if len(c.Names) > 0 {
		name = strings.TrimPrefix(strings.TrimSpace(c.Names[0]), "/")
	}
	lowerName := strings.ToLower(name)

	if strings.Contains(project, "plugnmeet") || strings.Contains(lowerName, "plugnmeet") {
		if service == "" {
			service = inferServiceName(lowerName)
		}
		return service, true
	}
	// If the container explicitly belongs to another compose project, only match exclusive media/pnm services
	// so we don't accidentally pull in unrelated nginx/redis/mariadb containers on the same host.
	if project != "" {
		if isExclusivePlugNmeetService(service) {
			return service, true
		}
		return "", false
	}
	if _, known := servicePriority[service]; known {
		return service, true
	}
	return "", false
}

func inferServiceName(containerName string) string {
	for svc := range servicePriority {
		if strings.Contains(containerName, svc) {
			return svc
		}
	}
	return containerName
}

func shortenImage(img string) string {
	img = strings.TrimSpace(img)
	if idx := strings.LastIndex(img, "/"); idx >= 0 && idx+1 < len(img) {
		return img[idx+1:]
	}
	return img
}

func (d *dockerClient) fetchComponents(ctx context.Context, now time.Time) ([]ComponentStatus, bool) {
	if !d.available() {
		return nil, false
	}

	var list []dockerContainerSummary
	if err := d.getJSON(ctx, "/containers/json?all=1", &list); err != nil {
		return nil, false
	}

	type matched struct {
		service string
		summary dockerContainerSummary
	}
	var targets []matched
	for _, c := range list {
		if svc, ok := isPlugNmeetContainer(c); ok {
			targets = append(targets, matched{service: svc, summary: c})
		}
	}

	results := make([]ComponentStatus, len(targets))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)

	for i, t := range targets {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, item matched) {
			defer wg.Done()
			defer func() { <-sem }()

			c := item.summary
			name := ""
			if len(c.Names) > 0 {
				name = strings.TrimPrefix(c.Names[0], "/")
			}
			status := ComponentStatus{
				Service:       item.service,
				ContainerName: name,
				Image:         shortenImage(c.Image),
				State:         strings.ToLower(strings.TrimSpace(c.State)),
				StatusText:    c.Status,
			}

			inspectCtx, cancelInspect := context.WithTimeout(ctx, 2*time.Second)
			var insp dockerContainerInspect
			if err := d.getJSON(inspectCtx, "/containers/"+c.ID+"/json", &insp); err == nil {
				status.RestartCount = insp.RestartCount
				if insp.State.Health != nil && insp.State.Health.Status != "" {
					hs := strings.ToLower(insp.State.Health.Status)
					if hs == "unhealthy" {
						status.State = "unhealthy"
					}
				}
				if (status.State == "running" || status.State == "unhealthy") && insp.State.StartedAt != "" {
					if started, perr := time.Parse(time.RFC3339Nano, insp.State.StartedAt); perr == nil && !started.IsZero() && started.Year() > 2000 {
						up := int64(now.Sub(started).Seconds())
						if up > 0 {
							status.UptimeSec = up
						}
					}
				}
			}
			cancelInspect()

			if status.State == "running" || status.State == "unhealthy" {
				statsCtx, cancelStats := context.WithTimeout(ctx, 4*time.Second)
				var st dockerStatsPayload
				if err := d.getJSON(statsCtx, "/containers/"+c.ID+"/stats?stream=false&one-shot=false", &st); err == nil {
					status.HasStats = true
					status.CPUPercent = calcDockerCPUPercent(&st)
					status.MemUsedBytes = calcDockerMemBytes(&st)
					status.MemLimitBytes = st.MemoryStats.Limit
					for _, netSt := range st.Networks {
						status.NetRxBytes += netSt.RxBytes
						status.NetTxBytes += netSt.TxBytes
					}
				}
				cancelStats()
			}

			results[idx] = status
		}(i, t)
	}
	wg.Wait()

	sortComponents(results)
	return results, true
}

func calcDockerCPUPercent(st *dockerStatsPayload) float64 {
	if st == nil {
		return 0
	}
	if st.CPUStats.CPUUsage.TotalUsage <= st.PreCPUStats.CPUUsage.TotalUsage ||
		st.CPUStats.SystemCPUUsage <= st.PreCPUStats.SystemCPUUsage {
		return 0
	}
	cpuDelta := float64(st.CPUStats.CPUUsage.TotalUsage - st.PreCPUStats.CPUUsage.TotalUsage)
	sysDelta := float64(st.CPUStats.SystemCPUUsage - st.PreCPUStats.SystemCPUUsage)
	if sysDelta <= 0 {
		return 0
	}
	cpus := float64(st.CPUStats.OnlineCPUs)
	if cpus <= 0 {
		cpus = float64(len(st.CPUStats.CPUUsage.PercpuUsage))
	}
	if cpus <= 0 {
		cpus = 1
	}
	return roundTo((cpuDelta/sysDelta)*cpus*100.0, 1)
}

func calcDockerMemBytes(st *dockerStatsPayload) uint64 {
	if st == nil {
		return 0
	}
	usage := st.MemoryStats.Usage
	// Match `docker stats` working set calculation across cgroup v1 (cache) and v2 (inactive_file).
	cache := st.MemoryStats.Stats["inactive_file"]
	if cache == 0 {
		cache = st.MemoryStats.Stats["cache"]
	}
	if usage > cache {
		return usage - cache
	}
	return usage
}

func isAbnormalState(c ComponentStatus) bool {
	if c.ProbeOK != nil && !*c.ProbeOK {
		return true
	}
	switch strings.ToLower(c.State) {
	case "running", "healthy":
		return false
	default:
		return true
	}
}

func sortComponents(items []ComponentStatus) {
	sort.SliceStable(items, func(i, j int) bool {
		abI := isAbnormalState(items[i])
		abJ := isAbnormalState(items[j])
		if abI != abJ {
			return abI
		}
		pI, okI := servicePriority[items[i].Service]
		if !okI {
			pI = 99
		}
		pJ, okJ := servicePriority[items[j].Service]
		if !okJ {
			pJ = 99
		}
		if pI != pJ {
			return pI < pJ
		}
		return items[i].Service < items[j].Service
	})
}
