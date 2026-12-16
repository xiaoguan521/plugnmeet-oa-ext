package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"plugnmeet-oa-ext/internal/config"
	"plugnmeet-oa-ext/internal/handler"
	"plugnmeet-oa-ext/internal/monitor"
	"plugnmeet-oa-ext/internal/oa"
	"plugnmeet-oa-ext/internal/pnm"
	"plugnmeet-oa-ext/internal/store"
)

func main() {
	defaultCfg := os.Getenv("OA_EXT_CONFIG")
	if defaultCfg == "" {
		defaultCfg = "/app/config.yaml"
	}
	cfgPath := flag.String("config", defaultCfg, "path to oa-ext config.yaml")
	flag.Parse()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("load config failed: %v", err)
	}

	roomStore := store.NewRedisRoomStore(
		cfg.Redis.Addr,
		cfg.Redis.Password,
		cfg.Redis.DB,
		cfg.Redis.KeyPrefix,
		cfg.Redis.TTL,
	)
	defer roomStore.Close()

	pingCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	if err := roomStore.Ping(pingCtx); err != nil {
		log.Printf("warning: redis ping failed at startup (%s): %v", cfg.Redis.Addr, err)
	}
	cancel()

	pnmClient := pnm.NewHTTPClient(
		cfg.PlugNmeet.InternalURL,
		cfg.PlugNmeet.APIKey,
		cfg.PlugNmeet.Secret,
		cfg.PlugNmeet.Timeout,
	)
	oaClient := oa.NewHTTPClient(
		cfg.OA.OrgAPIURL,
		cfg.OA.AllowedHookHosts,
		cfg.OA.AuthHeaderName,
		cfg.OA.AuthHeaderValue,
		cfg.OA.Timeout,
		cfg.OA.InsecureSkipVerify,
	)
	if cfg.OA.OrgMode == "jby" {
		oaClient.WithJBYOrg(oa.JBYOptions{
			TxlcxURL:          cfg.OA.JBY.TxlcxURL,
			GroupSearchURL:    cfg.OA.JBY.GroupSearchURL,
			JGBH:              cfg.OA.JBY.JGBH,
			ZXBM:              cfg.OA.JBY.ZXBM,
			Client:            cfg.OA.JBY.Client,
			Channel:           cfg.OA.JBY.Channel,
			FFBM:              cfg.OA.JBY.FFBM,
			DefaultDeptIDs:    cfg.OA.JBY.DefaultDeptIDs,
			DefaultRoles:      cfg.OA.JBY.DefaultRoles,
			DefaultMainDeptID: cfg.OA.JBY.DefaultMainDeptID,
			DefaultUserID:     cfg.OA.JBY.DefaultUserID,
		})
	}

	meetingHandler := handler.NewMeetingHandler(cfg, pnmClient, roomStore)
	clientHandler := handler.NewClientHandler(cfg, pnmClient, oaClient, roomStore)
	adminHandler := handler.NewAdminHandler(cfg, pnmClient, roomStore)

	var monCollector *monitor.Collector
	if cfg.Admin.Enabled {
		monCollector = monitor.NewCollector(monitor.Options{
			PNMInternalURL: cfg.PlugNmeet.InternalURL,
			RedisClient:    roomStore.Client(),
		})
		monCollector.Start(context.Background())
		defer monCollector.Stop()
		adminHandler.SetMonitor(monCollector)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/ext/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"status":true,"msg":"ok"}`))
	})
	mux.HandleFunc("/ext/oa/meeting/create", meetingHandler.HandleCreateMeeting)
	mux.HandleFunc("/ext/client/org/tree", clientHandler.HandleOrgTree)
	mux.HandleFunc("/ext/client/org/avatars", clientHandler.HandleOrgAvatars)
	mux.HandleFunc("/ext/client/meeting/invite", clientHandler.HandleInvite)
	mux.HandleFunc("/ext/client/meeting/host-left", clientHandler.HandleHostLeft)
	mux.HandleFunc("/ext/client/meeting/share-info", clientHandler.HandleShareInfo)
	mux.HandleFunc("/ext/client/meeting/public-info", clientHandler.HandlePublicMeetingInfo)
	mux.HandleFunc("/ext/client/meeting/public-join", clientHandler.HandlePublicMeetingJoin)
	mux.HandleFunc("/ext/client/meeting/mobile-create", meetingHandler.HandleMobileCreateMeeting)
	adminHandler.RegisterRoutes(mux)

	srv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	go func() {
		log.Printf("plugnmeet-oa-ext listening on %s", cfg.Server.Listen)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server failed: %v", err)
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown error: %v", err)
	}
}
