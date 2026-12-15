package monitor

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHostSampler_ProcParsingAndNetFilter(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "net"), 0o755); err != nil {
		t.Fatal(err)
	}

	write := func(rel, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write("stat", "cpu  100 0 100 800 0 0 0 0 0 0\ncpu0 50 0 50 400 0 0 0 0 0 0\ncpu1 50 0 50 400 0 0 0 0 0 0\n")
	write("loadavg", "0.42 0.31 0.25 1/120 4567\n")
	write("uptime", "172800.50 300000.00\n")
	write("meminfo", "MemTotal:       16384000 kB\nMemFree:         2000000 kB\nMemAvailable:    8192000 kB\nSwapTotal:       4096000 kB\nSwapFree:        3072000 kB\n")
	write("net/dev", `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 99999999 100 0 0 0 0 0 0 99999999 100 0 0 0 0 0 0
docker0: 88888888 100 0 0 0 0 0 0 88888888 100 0 0 0 0 0 0
veth12a: 77777777 100 0 0 0 0 0 0 77777777 100 0 0 0 0 0 0
  ens192: 1000000 10 0 0 0 0 0 0 2000000 20 0 0 0 0 0 0
`)

	hs := newHostSampler(dir, dir, dir)
	t0 := time.Unix(1765700000, 0).UTC()
	snap0 := hs.sample(t0)
	if snap0.CPUCores != 2 || snap0.MemPercent != 50.0 || snap0.SwapPercent != 25.0 || snap0.Load1 != 0.42 || snap0.UptimeSec != 172800 {
		t.Fatalf("unexpected initial host snapshot: %+v", snap0)
	}
	if len(snap0.NetInterfaces) != 1 || snap0.NetInterfaces[0] != "ens192" {
		t.Fatalf("expected virtual interfaces filtered out, got %+v", snap0.NetInterfaces)
	}

	// Second sample 10s later: CPU busy +250 / total +1000 => 25.0%; rx +12,500,000 B => 10 Mbps; tx +25,000,000 B => 20 Mbps.
	write("stat", "cpu  250 0 200 1550 0 0 0 0 0 0\ncpu0 125 0 100 775 0 0 0 0 0 0\ncpu1 125 0 100 775 0 0 0 0 0 0\n")
	write("net/dev", `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 99999999 100 0 0 0 0 0 0 99999999 100 0 0 0 0 0 0
  ens192: 13500000 100 0 0 0 0 0 0 27000000 200 0 0 0 0 0 0
`)
	snap1 := hs.sample(t0.Add(10 * time.Second))
	if snap1.CPUPercent != 25.0 {
		t.Fatalf("expected CPU 25.0%%, got %.1f%%", snap1.CPUPercent)
	}
	if snap1.NetRxMbps != 10.0 || snap1.NetTxMbps != 20.0 {
		t.Fatalf("expected Net Rx=10.00 / Tx=20.00 Mbps, got Rx=%.2f Tx=%.2f", snap1.NetRxMbps, snap1.NetTxMbps)
	}

	// Verify /host/proc/1/net/dev takes precedence over /host/proc/net/dev (host root netns vs container netns).
	if err := os.MkdirAll(filepath.Join(dir, "1", "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	write("1/net/dev", `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
  ethHost0: 5000000 50 0 0 0 0 0 0 6000000 60 0 0 0 0 0 0
`)
	snap2 := hs.sample(t0.Add(20 * time.Second))
	if len(snap2.NetInterfaces) != 1 || snap2.NetInterfaces[0] != "ethHost0" {
		t.Fatalf("expected PID 1 host netns interface ethHost0, got %+v", snap2.NetInterfaces)
	}
}

func TestDockerClient_FetchComponentsAndSorting(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/json":
			_, _ = w.Write([]byte(`[
				{"Id":"c1","Names":["/plugnmeet-livekit-1"],"Image":"harbor.example.com/pnm/livekit-server:latest","State":"running","Status":"Up 2 hours","Labels":{"com.docker.compose.project":"plugnmeet","com.docker.compose.service":"livekit"}},
				{"Id":"c2","Names":["/plugnmeet-nginx-1"],"Image":"nginx:alpine","State":"restarting","Status":"Restarting (1) 5 seconds ago","Labels":{"com.docker.compose.project":"plugnmeet","com.docker.compose.service":"nginx"}},
				{"Id":"c3","Names":["/unrelated-redis"],"Image":"redis:7","State":"running","Status":"Up 1 day","Labels":{"com.docker.compose.project":"other-app","com.docker.compose.service":"redis"}},
				{"Id":"c4","Names":["/plugnmeet-mariadb-1"],"Image":"mariadb:10.11","State":"running","Status":"Up 30 minutes (unhealthy)","Labels":{"com.docker.compose.project":"plugnmeet","com.docker.compose.service":"mariadb"}}
			]`))
		case "/containers/c1/json":
			_, _ = w.Write([]byte(`{"RestartCount":0,"State":{"Status":"running","StartedAt":"2026-12-15T08:00:00Z"}}`))
		case "/containers/c1/stats":
			_, _ = w.Write([]byte(`{
				"cpu_stats":{"cpu_usage":{"total_usage":200000000},"system_cpu_usage":1000000000,"online_cpus":4},
				"precpu_stats":{"cpu_usage":{"total_usage":100000000},"system_cpu_usage":600000000},
				"memory_stats":{"usage":536870912,"limit":4294967296,"stats":{"inactive_file":134217728}},
				"networks":{"eth0":{"rx_bytes":1024,"tx_bytes":2048}}
			}`))
		case "/containers/c2/json":
			_, _ = w.Write([]byte(`{"RestartCount":3,"State":{"Status":"restarting","StartedAt":"2026-12-15T09:59:55Z"}}`))
		case "/containers/c4/json":
			_, _ = w.Write([]byte(`{"RestartCount":1,"State":{"Status":"running","StartedAt":"2026-12-15T09:30:00Z","Health":{"Status":"unhealthy"}}}`))
		case "/containers/c4/stats":
			_, _ = w.Write([]byte(`{"memory_stats":{"usage":104857600,"limit":1073741824,"stats":{}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dc := &dockerClient{
		baseURL: srv.URL,
		http:    srv.Client(),
	}
	now, _ := time.Parse(time.RFC3339, "2026-12-15T10:00:00Z")
	comps, ok := dc.fetchComponents(context.Background(), now)
	if !ok || len(comps) != 3 {
		t.Fatalf("expected 3 matched plugnmeet containers (excluding other-app redis), ok=%v len=%d", ok, len(comps))
	}
	// Abnormal containers sorted first (nginx priority 6 before mariadb priority 8)
	if comps[0].Service != "nginx" || comps[0].State != "restarting" || comps[0].RestartCount != 3 {
		t.Fatalf("expected restarting nginx first, got %+v", comps[0])
	}
	if comps[1].Service != "mariadb" || comps[1].State != "unhealthy" || comps[1].UptimeSec != 1800 {
		t.Fatalf("expected unhealthy mariadb to preserve uptime=1800s, got %+v", comps[1])
	}
	// Livekit CPU: (100M / 400M) * 4 * 100 = 100.0%; Mem: 512MB - 128MB = 384MB
	if comps[2].Service != "livekit" || !comps[2].HasStats || comps[2].CPUPercent != 100.0 || comps[2].MemUsedBytes != 402653184 || comps[2].UptimeSec != 7200 {
		t.Fatalf("unexpected livekit stats: %+v", comps[2])
	}
}

func TestDownsampleAndHistorySummary(t *testing.T) {
	c := NewCollector(Options{})
	now := time.Now().UTC().Unix()
	pts := make([]HistoryPoint, 300)
	for i := 0; i < 300; i++ {
		pts[i] = HistoryPoint{
			TS:     now - int64((300-i)*10),
			CPU:    float64(i % 80),
			Mem:    55.0,
			RxMbps: float64(i%10) + 1.5,
			TxMbps: float64(i%12) + 2.0,
			Disk:   40.0,
		}
	}
	c.mu.Lock()
	c.history = pts
	c.mu.Unlock()

	res := c.QueryHistory("1h")
	if res.Range != "1h" || len(res.Points) != maxReturnedPoints {
		t.Fatalf("expected downsampled %d points, got range=%s len=%d", maxReturnedPoints, res.Range, len(res.Points))
	}
	if res.Summary.PeakCPU != 79.0 || res.Summary.PeakTxMbps != 13.0 {
		t.Fatalf("unexpected history summary: %+v", res.Summary)
	}
}

func TestProbeNATSHandshake(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("INFO {\"server_id\":\"NATS1\",\"version\":\"2.10.24\",\"jetstream\":true}\r\n"))
	}()

	p := &prober{natsAddr: ln.Addr().String()}
	res := p.probeNATS(context.Background())
	if !res.ok || !strings.Contains(res.detail, "v2.10.24") || !strings.Contains(res.detail, "JetStream") {
		t.Fatalf("unexpected NATS probe result: %+v", res)
	}
}
