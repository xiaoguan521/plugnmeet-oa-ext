package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

type probeResult struct {
	service   string
	ok        bool
	latencyMs int64
	detail    string
}

type prober struct {
	pnmInternalURL string
	natsMonURL     string
	mariadbAddr    string
	nginxAddrs     []string
	redisClient    *redis.Client
	httpClient     *http.Client
	startedAt      time.Time
}

func newProber(pnmInternalURL string, redisClient *redis.Client, startedAt time.Time) *prober {
	return &prober{
		pnmInternalURL: strings.TrimRight(strings.TrimSpace(pnmInternalURL), "/"),
		natsMonURL:     "http://nats:8222/varz",
		mariadbAddr:    "mariadb:3306",
		nginxAddrs:     []string{"nginx:443", "nginx:80"},
		redisClient:    redisClient,
		httpClient: &http.Client{
			Timeout: 2500 * time.Millisecond,
		},
		startedAt: startedAt,
	}
}

func (p *prober) probeAll(ctx context.Context) map[string]probeResult {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	var mu sync.Mutex
	out := make(map[string]probeResult, 6)
	set := func(r probeResult) {
		mu.Lock()
		out[r.service] = r
		mu.Unlock()
	}

	var wg sync.WaitGroup

	// 1. plugnmeet-server /healthCheck
	if p.pnmInternalURL != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			set(p.probeHTTP(ctx, "plugnmeet-server", p.pnmInternalURL+"/healthCheck", "HTTP 健康检查正常"))
		}()
	}

	// 2. redis PING + INFO
	if p.redisClient != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			set(p.probeRedis(ctx))
		}()
	}

	// 3. nats 8222/varz
	if p.natsMonURL != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			set(p.probeNATS(ctx))
		}()
	}

	// 4. mariadb TCP
	if p.mariadbAddr != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			set(p.probeTCP(ctx, "mariadb", p.mariadbAddr, "TCP 3306 连通"))
		}()
	}

	// 5. nginx TCP (try 443 first, fallback to 80)
	if len(p.nginxAddrs) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			set(p.probeTCPAny(ctx, "nginx", p.nginxAddrs, "入口端口连通"))
		}()
	}

	// 6. plugnmeet-oa-ext self runtime
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	set(probeResult{
		service:   "plugnmeet-oa-ext",
		ok:        true,
		latencyMs: 0,
		detail:    fmt.Sprintf("协程 %d · 堆 %.1f MB", runtime.NumGoroutine(), float64(ms.HeapAlloc)/(1024*1024)),
	})

	wg.Wait()
	return out
}

func (p *prober) probeHTTP(ctx context.Context, service, targetURL, okText string) probeResult {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return probeResult{service: service, ok: false, detail: err.Error()}
	}
	resp, err := p.httpClient.Do(req)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		return probeResult{service: service, ok: false, latencyMs: lat, detail: "连接失败"}
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return probeResult{service: service, ok: true, latencyMs: lat, detail: fmt.Sprintf("%s (%dms)", okText, lat)}
	}
	return probeResult{service: service, ok: false, latencyMs: lat, detail: fmt.Sprintf("HTTP %d", resp.StatusCode)}
}

func (p *prober) probeTCP(ctx context.Context, service, addr, okText string) probeResult {
	start := time.Now()
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		return probeResult{service: service, ok: false, latencyMs: lat, detail: "端口不可达"}
	}
	_ = conn.Close()
	return probeResult{service: service, ok: true, latencyMs: lat, detail: fmt.Sprintf("%s (%dms)", okText, lat)}
}

func (p *prober) probeTCPAny(ctx context.Context, service string, addrs []string, okText string) probeResult {
	var last probeResult
	for _, addr := range addrs {
		label := okText
		if _, port, err := net.SplitHostPort(addr); err == nil && port != "" {
			label = fmt.Sprintf("TCP %s 连通", port)
		}
		res := p.probeTCP(ctx, service, addr, label)
		if res.ok {
			return res
		}
		last = res
	}
	if last.service == "" {
		return probeResult{service: service, ok: false, detail: "端口不可达"}
	}
	return last
}

func (p *prober) probeRedis(ctx context.Context) probeResult {
	start := time.Now()
	if err := p.redisClient.Ping(ctx).Err(); err != nil {
		return probeResult{service: "redis", ok: false, latencyMs: time.Since(start).Milliseconds(), detail: "PING 失败"}
	}
	lat := time.Since(start).Milliseconds()
	info, err := p.redisClient.Info(ctx, "memory", "clients", "stats").Result()
	if err != nil {
		return probeResult{service: "redis", ok: true, latencyMs: lat, detail: fmt.Sprintf("PING %dms", lat)}
	}
	kv := parseRedisInfo(info)
	parts := make([]string, 0, 3)
	if mem := kv["used_memory_human"]; mem != "" {
		parts = append(parts, "内存 "+mem)
	}
	if cl := kv["connected_clients"]; cl != "" {
		parts = append(parts, "连接 "+cl)
	}
	if ops := kv["instantaneous_ops_per_sec"]; ops != "" {
		parts = append(parts, ops+" ops/s")
	}
	detail := fmt.Sprintf("PING %dms", lat)
	if len(parts) > 0 {
		detail = strings.Join(parts, " · ") + fmt.Sprintf(" (%dms)", lat)
	}
	return probeResult{service: "redis", ok: true, latencyMs: lat, detail: detail}
}

func parseRedisInfo(raw string) map[string]string {
	res := make(map[string]string, 16)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if idx := strings.IndexByte(line, ':'); idx > 0 {
			res[line[:idx]] = line[idx+1:]
		}
	}
	return res
}

func (p *prober) probeNATS(ctx context.Context) probeResult {
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.natsMonURL, nil)
	if err != nil {
		return probeResult{service: "nats", ok: false, detail: err.Error()}
	}
	resp, err := p.httpClient.Do(req)
	lat := time.Since(start).Milliseconds()
	if err != nil {
		return probeResult{service: "nats", ok: false, latencyMs: lat, detail: "8222 监控不可达"}
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil || resp.StatusCode >= 400 {
		return probeResult{service: "nats", ok: false, latencyMs: lat, detail: fmt.Sprintf("HTTP %d", resp.StatusCode)}
	}
	var varz struct {
		Connections int    `json:"connections"`
		InMsgs      uint64 `json:"in_msgs"`
		OutMsgs     uint64 `json:"out_msgs"`
		Mem         uint64 `json:"mem"`
	}
	if err := json.Unmarshal(body, &varz); err != nil {
		return probeResult{service: "nats", ok: true, latencyMs: lat, detail: fmt.Sprintf("在线 (%dms)", lat)}
	}
	detail := fmt.Sprintf("连接 %d · 消息 %d/%d (%dms)", varz.Connections, varz.InMsgs, varz.OutMsgs, lat)
	return probeResult{service: "nats", ok: true, latencyMs: lat, detail: detail}
}
