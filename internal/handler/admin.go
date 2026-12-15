package handler

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"plugnmeet-oa-ext/internal/adminui"
	"plugnmeet-oa-ext/internal/config"
	"plugnmeet-oa-ext/internal/monitor"
	"plugnmeet-oa-ext/internal/pnm"
	"plugnmeet-oa-ext/internal/store"

	"github.com/redis/go-redis/v9"
)

const (
	adminSessionCookieName     = "pnm_admin_session"
	adminMaxLoginFailures      = 5
	adminLockoutWindow         = 5 * time.Minute
	adminMaxAnalyticsCache     = 2000
	adminAnalyticsRedisPrefix  = "oa_ext:analytics:v1:"
	adminAnalyticsRedisTTL     = 30 * 24 * time.Hour
	adminPastStatsCacheTTL     = 30 * time.Second
)

type AdminHandler struct {
	cfg     *config.Config
	pnm     pnm.Client
	store   store.RoomStore
	monitor *monitor.Collector
	now     func() time.Time
	signKey []byte

	loginMu   sync.Mutex
	loginFail map[string]*loginAttempt

	analyticsMu    sync.RWMutex
	analyticsCache map[string]*pastRoomAnalytics

	pastStatsMu    sync.Mutex
	pastStatsCache map[string]*pastStatsCacheEntry
}

type pastRoomAnalytics struct {
	PeakParticipants  int64                  `json:"peak_participants"`
	TotalParticipants int64                  `json:"total_participants"`
	Participants      []adminParticipantItem `json:"participants,omitempty"`
}

type loginAttempt struct {
	count       int
	windowStart time.Time
	lockedUntil time.Time
}

type adminSessionPayload struct {
	Username string `json:"u"`
	Exp      int64  `json:"exp"`
}

func NewAdminHandler(cfg *config.Config, pnmClient pnm.Client, roomStore store.RoomStore) *AdminHandler {
	// Derive signing key from both API secret and admin password so changing
	// either immediately invalidates all existing admin sessions.
	sum := sha256.Sum256([]byte("pnm-admin-session:" + cfg.PlugNmeet.Secret + ":" + cfg.Admin.Password))
	return &AdminHandler{
		cfg:            cfg,
		pnm:            pnmClient,
		store:          roomStore,
		now:            time.Now,
		signKey:        sum[:],
		loginFail:      make(map[string]*loginAttempt),
		analyticsCache: make(map[string]*pastRoomAnalytics),
		pastStatsCache: make(map[string]*pastStatsCacheEntry),
	}
}

func (h *AdminHandler) SetMonitor(m *monitor.Collector) {
	h.monitor = m
}

func (h *AdminHandler) RegisterRoutes(mux *http.ServeMux) {
	mux.HandleFunc("/ext/admin", h.handleRootRedirect)
	mux.HandleFunc("/ext/admin/", h.handlePage)
	mux.HandleFunc("/ext/admin/api/login", h.handleLogin)
	mux.HandleFunc("/ext/admin/api/logout", h.handleLogout)
	mux.HandleFunc("/ext/admin/api/me", h.handleMe)
	mux.HandleFunc("/ext/admin/api/rooms/active", h.requireAuth(h.handleActiveRooms))
	mux.HandleFunc("/ext/admin/api/rooms/end", h.requireAuth(h.handleEndRoom))
	mux.HandleFunc("/ext/admin/api/rooms/join-link", h.requireAuth(h.handleJoinLink))
	mux.HandleFunc("/ext/admin/api/rooms/broadcast", h.requireAuth(h.handleBroadcast))
	mux.HandleFunc("/ext/admin/api/rooms/quick-create", h.requireAuth(h.handleQuickCreate))
	mux.HandleFunc("/ext/admin/api/rooms/past", h.requireAuth(h.handlePastRooms))
	mux.HandleFunc("/ext/admin/api/rooms/past/stats", h.requireAuth(h.handlePastRoomsStats))
	mux.HandleFunc("/ext/admin/api/recordings", h.requireAuth(h.handleRecordings))
	mux.HandleFunc("/ext/admin/api/recordings/download-url", h.requireAuth(h.handleRecordingDownloadURL))
	mux.HandleFunc("/ext/admin/api/recordings/delete", h.requireAuth(h.handleDeleteRecordings))
	mux.HandleFunc("/ext/admin/api/monitor/overview", h.requireAuth(h.handleMonitorOverview))
	mux.HandleFunc("/ext/admin/api/monitor/history", h.requireAuth(h.handleMonitorHistory))
}

func (h *AdminHandler) handleRootRedirect(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.Admin.Enabled {
		http.NotFound(w, r)
		return
	}
	http.Redirect(w, r, "/ext/admin/", http.StatusFound)
}

func (h *AdminHandler) handlePage(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.Admin.Enabled {
		http.NotFound(w, r)
		return
	}
	if r.URL.Path != "/ext/admin/" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store, no-cache, must-revalidate")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodGet {
		_, _ = w.Write(adminui.IndexHTML)
	}
}

func (h *AdminHandler) handleLogin(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.Admin.Enabled {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	ip := extractClientIP(r)
	if retryAfter := h.checkLoginLockout(ip); retryAfter > 0 {
		log.Printf("[admin-audit] user=- ip=%s action=login target=admin result=locked retry_after=%ds", ip, int(retryAfter.Seconds()))
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"status": false,
			"msg":    fmt.Sprintf("登录失败次数过多，请 %d 秒后重试", int(retryAfter.Seconds())+1),
		})
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请求格式错误"})
		return
	}

	req.Username = strings.TrimSpace(req.Username)
	userOK := subtle.ConstantTimeCompare([]byte(req.Username), []byte(h.cfg.Admin.Username)) == 1
	passOK := verifyAdminPassword(req.Password, h.cfg.Admin.Password)
	if !userOK || !passOK {
		h.recordLoginFailure(ip)
		log.Printf("[admin-audit] user=%q ip=%s action=login target=admin result=failed", req.Username, ip)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"status": false, "msg": "用户名或密码错误"})
		return
	}

	h.clearLoginFailures(ip)
	token, exp, err := h.issueSessionCookie(req.Username)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "生成会话失败"})
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    token,
		Path:     "/ext/admin",
		Expires:  exp,
		MaxAge:   int(h.cfg.Admin.SessionTTL.Seconds()),
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
	log.Printf("[admin-audit] user=%q ip=%s action=login target=admin result=ok", req.Username, ip)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"username": req.Username,
		},
	})
}

func (h *AdminHandler) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.Admin.Enabled {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	user, _ := h.authenticateRequest(r)
	http.SetCookie(w, &http.Cookie{
		Name:     adminSessionCookieName,
		Value:    "",
		Path:     "/ext/admin",
		MaxAge:   -1,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteStrictMode,
	})
	if user != "" {
		log.Printf("[admin-audit] user=%q ip=%s action=logout target=admin result=ok", user, extractClientIP(r))
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": true, "msg": "success"})
}

func (h *AdminHandler) handleMe(w http.ResponseWriter, r *http.Request) {
	if !h.cfg.Admin.Enabled {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	user, ok := h.authenticateRequest(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"status": false, "msg": "未登录或会话已过期"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"username":        user,
			"public_base_url": h.cfg.PlugNmeet.PublicBaseURL,
		},
	})
}

func (h *AdminHandler) requireAuth(next func(w http.ResponseWriter, r *http.Request, adminUser string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !h.cfg.Admin.Enabled {
			http.NotFound(w, r)
			return
		}
		user, ok := h.authenticateRequest(r)
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"status": false, "msg": "未登录或会话已过期"})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		next(w, r, user)
	}
}

type adminParticipantItem struct {
	Identity string `json:"identity"`
	ExUserID string `json:"ex_user_id,omitempty"`
	Name     string `json:"name"`
	IsAdmin  bool   `json:"is_admin"`
}

type adminActiveRoomItem struct {
	RoomID             string                 `json:"room_id"`
	SID                string                 `json:"sid"`
	RoomTitle          string                 `json:"room_title"`
	JoinedParticipants int64                  `json:"joined_participants"`
	IsRecording        bool                   `json:"is_recording"`
	IsBreakoutRoom     bool                   `json:"is_breakout_room"`
	CreationTime       int64                  `json:"creation_time"`
	EmptyTimeout       uint32                 `json:"empty_timeout"`
	CreatedBy          string                 `json:"created_by,omitempty"`
	OAMeetingID        string                 `json:"oa_meeting_id,omitempty"`
	JGBH               string                 `json:"jgbh,omitempty"`
	Participants       []adminParticipantItem `json:"participants"`
}

func (h *AdminHandler) handleActiveRooms(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	rooms, err := h.pnm.GetActiveRoomsInfo(r.Context())
	if err != nil {
		log.Printf("[admin] getActiveRoomsInfo failed: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "查询活跃会议失败: " + err.Error()})
		return
	}

	items := make([]adminActiveRoomItem, 0, len(rooms))
	var totalParticipants int64
	var recordingCount int
	for _, rm := range rooms {
		if rm == nil {
			continue
		}
		participants := make([]adminParticipantItem, 0, len(rm.Participants))
		for _, p := range rm.Participants {
			if pnm.IsInternalUser(p.Identity) {
				continue
			}
			participants = append(participants, adminParticipantItem{
				Identity: p.Identity,
				ExUserID: p.ExUserID,
				Name:     p.Name,
				IsAdmin:  p.IsAdmin,
			})
		}
		liveCount := int64(len(participants))
		if liveCount == 0 && int64(rm.RoomInfo.JoinedParticipants) > 0 {
			// User may be connected on NATS signaling before LiveKit media finishes connecting.
			liveCount = int64(rm.RoomInfo.JoinedParticipants)
		}
		item := adminActiveRoomItem{
			RoomID:             rm.RoomInfo.RoomID,
			SID:                rm.RoomInfo.SID,
			RoomTitle:          rm.RoomInfo.RoomTitle,
			JoinedParticipants: liveCount,
			IsRecording:        rm.RoomInfo.IsRecording == 1,
			IsBreakoutRoom:     rm.RoomInfo.IsBreakoutRoom == 1,
			CreationTime:       int64(rm.RoomInfo.CreationTime),
			EmptyTimeout:       1800, // plugNmeet-server default when unknown
			Participants:       participants,
		}
		if h.store != nil {
			if meta, mErr := h.store.GetRoom(r.Context(), rm.RoomInfo.RoomID); mErr == nil && meta != nil {
				item.CreatedBy = meta.CreatedBy
				item.OAMeetingID = meta.OAMeetingID
				item.JGBH = meta.JGBH
				if item.RoomTitle == "" {
					item.RoomTitle = meta.RoomTitle
				}
				if item.CreationTime == 0 && meta.CreatedAt > 0 {
					item.CreationTime = meta.CreatedAt
				}
				if meta.EmptyTimeout >= 120 {
					item.EmptyTimeout = meta.EmptyTimeout
				}
			}
		}
		totalParticipants += item.JoinedParticipants
		if item.IsRecording {
			recordingCount++
		}
		items = append(items, item)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"rooms":              items,
			"active_room_count":  len(items),
			"total_participants": totalParticipants,
			"recording_count":    recordingCount,
			"server_time":        h.now().UTC().Unix(),
		},
	})
}

func (h *AdminHandler) handleEndRoom(w http.ResponseWriter, r *http.Request, adminUser string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	var req struct {
		RoomID string `json:"room_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请求格式错误"})
		return
	}
	req.RoomID = strings.TrimSpace(req.RoomID)
	if req.RoomID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "room_id 不能为空"})
		return
	}

	if err := h.pnm.EndRoom(r.Context(), req.RoomID); err != nil {
		log.Printf("[admin-audit] user=%q ip=%s action=end_room target=%s result=failed err=%v", adminUser, extractClientIP(r), req.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "结束会议失败: " + err.Error()})
		return
	}
	h.invalidatePastStatsCache()
	log.Printf("[admin-audit] user=%q ip=%s action=end_room target=%s result=ok", adminUser, extractClientIP(r), req.RoomID)
	writeJSON(w, http.StatusOK, map[string]any{"status": true, "msg": "会议已结束"})
}

func (h *AdminHandler) invalidatePastStatsCache() {
	h.pastStatsMu.Lock()
	clear(h.pastStatsCache)
	h.pastStatsMu.Unlock()
}

func (h *AdminHandler) handleJoinLink(w http.ResponseWriter, r *http.Request, adminUser string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	var req struct {
		RoomID  string `json:"room_id"`
		Name    string `json:"name"`
		UserID  string `json:"user_id"`
		IsAdmin *bool  `json:"is_admin"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请求格式错误"})
		return
	}
	req.RoomID = strings.TrimSpace(req.RoomID)
	if req.RoomID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "room_id 不能为空"})
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = "运维管理员"
	}
	userID := strings.TrimSpace(req.UserID)
	if userID == "" {
		userID = "admin_" + randomHex(4)
	}
	isAdmin := true
	if req.IsAdmin != nil {
		isAdmin = *req.IsAdmin
	}

	token, err := h.pnm.GetJoinToken(r.Context(), pnm.GetJoinTokenReq{
		RoomID: req.RoomID,
		UserInfo: pnm.UserInfo{
			Name:    name,
			UserID:  userID,
			IsAdmin: isAdmin,
			UserMetadata: &pnm.UserMetadata{
				ExUserID: userID,
			},
		},
	})
	if err != nil {
		log.Printf("[admin-audit] user=%q ip=%s action=join_link target=%s result=failed err=%v", adminUser, extractClientIP(r), req.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "生成入会链接失败: " + err.Error()})
		return
	}

	relURL := "/?access_token=" + url.QueryEscape(token)
	publicURL := relURL
	if h.cfg.PlugNmeet.PublicBaseURL != "" {
		publicURL = h.cfg.PlugNmeet.PublicBaseURL + relURL
	}
	log.Printf("[admin-audit] user=%q ip=%s action=join_link target=%s join_user=%s is_admin=%v result=ok", adminUser, extractClientIP(r), req.RoomID, userID, isAdmin)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"room_id":         req.RoomID,
			"relative_url":    relURL,
			"public_join_url": publicURL,
		},
	})
}

func (h *AdminHandler) handleBroadcast(w http.ResponseWriter, r *http.Request, adminUser string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	var req struct {
		RoomID    string `json:"room_id"`
		Message   string `json:"message"`
		Level     string `json:"level"` // info | warning | error
		WithSound bool   `json:"with_sound"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请求格式错误"})
		return
	}
	req.RoomID = strings.TrimSpace(req.RoomID)
	req.Message = strings.TrimSpace(req.Message)
	if req.RoomID == "" || req.Message == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "room_id 和 message 不能为空"})
		return
	}

	notifType := "NATS_SYSTEM_NOTIFICATION_INFO"
	switch strings.ToLower(strings.TrimSpace(req.Level)) {
	case "warning":
		notifType = "NATS_SYSTEM_NOTIFICATION_WARNING"
	case "error":
		notifType = "NATS_SYSTEM_NOTIFICATION_ERROR"
	}

	err := h.pnm.BroadcastToRoom(r.Context(), pnm.BroadcastToRoomReq{
		RoomID: req.RoomID,
		NotificationMsg: &pnm.BroadcastToRoomNotificationMsg{
			Text:      req.Message,
			Type:      notifType,
			WithSound: req.WithSound,
		},
	})
	if err != nil {
		log.Printf("[admin-audit] user=%q ip=%s action=broadcast target=%s result=failed err=%v", adminUser, extractClientIP(r), req.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "发送广播失败: " + err.Error()})
		return
	}
	log.Printf("[admin-audit] user=%q ip=%s action=broadcast target=%s level=%s result=ok", adminUser, extractClientIP(r), req.RoomID, notifType)
	writeJSON(w, http.StatusOK, map[string]any{"status": true, "msg": "广播通知已发送"})
}

func (h *AdminHandler) handleQuickCreate(w http.ResponseWriter, r *http.Request, adminUser string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	var req struct {
		RoomID    string `json:"room_id"`
		RoomTitle string `json:"room_title"`
		HostName  string `json:"host_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请求格式错误"})
		return
	}
	roomID := strings.TrimSpace(req.RoomID)
	if roomID == "" {
		roomID = fmt.Sprintf("ops-%s-%s", h.now().Format("01021504"), randomHex(2))
	}
	roomTitle := strings.TrimSpace(req.RoomTitle)
	if roomTitle == "" {
		roomTitle = "运维临时会议"
	}
	hostName := strings.TrimSpace(req.HostName)
	if hostName == "" {
		hostName = "运维主持人"
	}
	hostID := "ops_" + randomHex(4)

	const quickCreateEmptyTimeout uint32 = 300
	roomInfo, err := h.pnm.CreateRoom(r.Context(), pnm.CreateRoomReq{
		RoomID:       roomID,
		EmptyTimeout: quickCreateEmptyTimeout,
		Metadata: pnm.RoomMetadata{
			RoomTitle: roomTitle,
			RoomFeatures: pnm.RoomCreateFeatures{
				AllowWebcams:     true,
				AllowScreenShare: true,
				EnableAnalytics:  true,
				RecordingFeatures: &pnm.RecordingFeatures{
					IsAllow:      true,
					IsAllowCloud: true,
					IsAllowLocal: false,
				},
			},
			ExtraData: map[string]string{
				"source": "admin_console",
			},
		},
	})
	if err != nil {
		log.Printf("[admin-audit] user=%q ip=%s action=quick_create target=%s result=failed err=%v", adminUser, extractClientIP(r), roomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "创建会议失败: " + err.Error()})
		return
	}

	if h.store != nil {
		_ = h.store.SaveRoom(r.Context(), store.RoomHookMeta{
			RoomID:       roomInfo.RoomID,
			RoomSID:      roomInfo.SID,
			RoomTitle:    roomTitle,
			CreatedBy:    adminUser,
			CreatedAt:    h.now().UTC().Unix(),
			EmptyTimeout: quickCreateEmptyTimeout,
		})
	}

	token, err := h.pnm.GetJoinToken(r.Context(), pnm.GetJoinTokenReq{
		RoomID: roomInfo.RoomID,
		UserInfo: pnm.UserInfo{
			Name:    hostName,
			UserID:  hostID,
			IsAdmin: true,
			UserMetadata: &pnm.UserMetadata{
				ExUserID: hostID,
			},
		},
	})
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "会议已创建但生成入会链接失败: " + err.Error()})
		return
	}

	relURL := "/?access_token=" + url.QueryEscape(token)
	publicURL := relURL
	if h.cfg.PlugNmeet.PublicBaseURL != "" {
		publicURL = h.cfg.PlugNmeet.PublicBaseURL + relURL
	}
	log.Printf("[admin-audit] user=%q ip=%s action=quick_create target=%s title=%q result=ok", adminUser, extractClientIP(r), roomInfo.RoomID, roomTitle)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"room_id":         roomInfo.RoomID,
			"sid":             roomInfo.SID,
			"room_title":      roomTitle,
			"relative_url":    relURL,
			"public_join_url": publicURL,
		},
	})
}

type adminPastRoomItem struct {
	RoomTitle          string                 `json:"room_title"`
	RoomID             string                 `json:"room_id"`
	RoomSID            string                 `json:"room_sid"`
	JoinedParticipants int64                  `json:"joined_participants"`
	PeakParticipants   int64                  `json:"peak_participants"`
	TotalParticipants  int64                  `json:"total_participants"`
	IsRunning          bool                   `json:"is_running"`
	HasAnalytics       bool                   `json:"has_analytics"`
	Participants       []adminParticipantItem `json:"participants,omitempty"`
	WebhookURL         string                 `json:"webhook_url,omitempty"`
	Created            string                 `json:"created"`
	Ended              string                 `json:"ended"`
	AnalyticsFileID    string                 `json:"analytics_file_id,omitempty"`
}

func isZeroOrInvalidEndedTime(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return true
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.IsZero() || t.Year() < 2000
		}
	}
	return strings.HasPrefix(s, "0001-")
}

type timeInterval struct {
	start int64
	end   int64
}

func computePeakParticipants(users []pnm.AnalyticsUserInfo, roomEndedSec int64) int64 {
	type sweepEvent struct {
		ts    int64
		delta int
	}

	roomEndedMs := roomEndedSec * 1000
	var events []sweepEvent
	var humanUsers int64

	for _, u := range users {
		if pnm.IsInternalUser(u.UserID) {
			continue
		}
		humanUsers++

		var joins, leaves []int64
		for _, ev := range u.Events {
			name := strings.ToLower(strings.TrimSpace(ev.Name))
			isJoin := name == "joined" || name == "user_joined"
			isLeave := name == "left" || name == "user_left"
			if !isJoin && !isLeave {
				continue
			}
			for _, v := range ev.Values {
				ts := int64(v.Time)
				if ts <= 0 && v.Value != "" {
					if parsed, err := strconv.ParseInt(strings.TrimSpace(v.Value), 10, 64); err == nil {
						ts = parsed
					}
				}
				if ts <= 0 {
					continue
				}
				// Normalize unix seconds to milliseconds if needed.
				if ts < 1_000_000_000_000 {
					ts *= 1000
				}
				if isJoin {
					joins = append(joins, ts)
				} else {
					leaves = append(leaves, ts)
				}
			}
		}

		if len(joins) == 0 {
			continue
		}
		sort.Slice(joins, func(i, j int) bool { return joins[i] < joins[j] })
		sort.Slice(leaves, func(i, j int) bool { return leaves[i] < leaves[j] })

		var intervals []timeInterval
		li := 0
		for _, jts := range joins {
			for li < len(leaves) && leaves[li] < jts {
				li++
			}
			var ets int64
			if li < len(leaves) {
				ets = leaves[li]
				li++
			} else if roomEndedMs > jts {
				ets = roomEndedMs
			} else {
				ets = jts + 1
			}
			if ets <= jts {
				ets = jts + 1
			}
			intervals = append(intervals, timeInterval{start: jts, end: ets})
		}

		// Merge overlapping intervals for the same user so quick reconnects don't double-count.
		sort.Slice(intervals, func(i, j int) bool { return intervals[i].start < intervals[j].start })
		merged := intervals[:0]
		for _, iv := range intervals {
			if len(merged) == 0 || iv.start > merged[len(merged)-1].end {
				merged = append(merged, iv)
			} else if iv.end > merged[len(merged)-1].end {
				merged[len(merged)-1].end = iv.end
			}
		}
		for _, iv := range merged {
			events = append(events,
				sweepEvent{ts: iv.start, delta: 1},
				sweepEvent{ts: iv.end, delta: -1},
			)
		}
	}

	if len(events) == 0 {
		if humanUsers > 0 {
			return 1
		}
		return 0
	}

	sort.Slice(events, func(i, j int) bool {
		if events[i].ts != events[j].ts {
			return events[i].ts < events[j].ts
		}
		// Process departures before arrivals at the exact same millisecond.
		return events[i].delta < events[j].delta
	})

	var cur, peak int64
	for _, ev := range events {
		cur += int64(ev.delta)
		if cur > peak {
			peak = cur
		}
	}
	if peak == 0 && humanUsers > 0 {
		peak = 1
	}
	if humanUsers > 0 && peak > humanUsers {
		peak = humanUsers
	}
	return peak
}

func (h *AdminHandler) redisClient() *redis.Client {
	if h.store == nil {
		return nil
	}
	if provider, ok := h.store.(interface{ Client() *redis.Client }); ok {
		return provider.Client()
	}
	return nil
}

func (h *AdminHandler) fetchPastRoomAnalytics(ctx context.Context, artifactID string) (*pastRoomAnalytics, error) {
	if artifactID == "" {
		return nil, nil
	}
	h.analyticsMu.RLock()
	cached, ok := h.analyticsCache[artifactID]
	h.analyticsMu.RUnlock()
	if ok {
		return cached, nil
	}

	if rc := h.redisClient(); rc != nil {
		if raw, err := rc.Get(ctx, adminAnalyticsRedisPrefix+artifactID).Bytes(); err == nil && len(raw) > 0 {
			var fromRedis pastRoomAnalytics
			if uErr := json.Unmarshal(raw, &fromRedis); uErr == nil {
				entry := &fromRedis
				h.storeAnalyticsMemCache(artifactID, entry)
				return entry, nil
			}
		}
	}

	token, err := h.pnm.GetArtifactDownloadToken(ctx, artifactID)
	if err != nil {
		return nil, err
	}
	raw, err := h.pnm.DownloadArtifact(ctx, token)
	if err != nil {
		return nil, err
	}
	var parsed pnm.AnalyticsResult
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, err
	}

	participants := make([]adminParticipantItem, 0, len(parsed.Users))
	for _, u := range parsed.Users {
		if pnm.IsInternalUser(u.UserID) {
			continue
		}
		participants = append(participants, adminParticipantItem{
			Identity: u.UserID,
			ExUserID: u.ExUserID,
			Name:     u.Name,
			IsAdmin:  u.IsAdmin,
		})
	}
	sort.Slice(participants, func(i, j int) bool {
		if participants[i].IsAdmin != participants[j].IsAdmin {
			return participants[i].IsAdmin
		}
		if participants[i].Name != participants[j].Name {
			return participants[i].Name < participants[j].Name
		}
		return participants[i].Identity < participants[j].Identity
	})

	total := int64(len(participants))
	var roomEndedSec int64
	if parsed.Room != nil {
		roomEndedSec = int64(parsed.Room.RoomEnded)
		if total == 0 && len(parsed.Users) == 0 && int64(parsed.Room.RoomTotalUsers) > 0 {
			total = int64(parsed.Room.RoomTotalUsers)
		}
	}
	peak := computePeakParticipants(parsed.Users, roomEndedSec)
	if peak == 0 && total > 0 {
		peak = total
	}

	entry := &pastRoomAnalytics{
		PeakParticipants:  peak,
		TotalParticipants: total,
		Participants:      participants,
	}

	h.storeAnalyticsMemCache(artifactID, entry)
	if rc := h.redisClient(); rc != nil {
		if data, mErr := json.Marshal(entry); mErr == nil {
			_ = rc.Set(ctx, adminAnalyticsRedisPrefix+artifactID, data, adminAnalyticsRedisTTL).Err()
		}
	}

	return entry, nil
}

func (h *AdminHandler) storeAnalyticsMemCache(artifactID string, entry *pastRoomAnalytics) {
	h.analyticsMu.Lock()
	if len(h.analyticsCache) >= adminMaxAnalyticsCache {
		h.analyticsCache = make(map[string]*pastRoomAnalytics, 64)
	}
	h.analyticsCache[artifactID] = entry
	h.analyticsMu.Unlock()
}

func (h *AdminHandler) handlePastRooms(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	q := r.URL.Query()
	from := parseUint32Query(q.Get("from"), 0)
	limit := parseUint32Query(q.Get("limit"), 20)
	if limit == 0 || limit > 100 {
		limit = 20
	}

	var roomIDs []string
	if rid := strings.TrimSpace(q.Get("room_id")); rid != "" {
		roomIDs = []string{rid}
	}

	res, err := h.pnm.FetchPastRooms(r.Context(), pnm.FetchPastRoomsReq{
		RoomIDs: roomIDs,
		From:    from,
		Limit:   limit,
		OrderBy: "DESC",
	})
	if err != nil {
		log.Printf("[admin] fetchPastRooms failed: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "查询历史会议失败: " + err.Error()})
		return
	}

	items := make([]adminPastRoomItem, len(res.RoomsList))
	for i, pr := range res.RoomsList {
		running := isZeroOrInvalidEndedTime(pr.Ended)
		ended := pr.Ended
		if running {
			ended = ""
		}
		items[i] = adminPastRoomItem{
			RoomTitle:          pr.RoomTitle,
			RoomID:             pr.RoomID,
			RoomSID:            pr.RoomSID,
			JoinedParticipants: int64(pr.JoinedParticipants),
			IsRunning:          running,
			WebhookURL:         pr.WebhookURL,
			Created:            pr.Created,
			Ended:              ended,
			AnalyticsFileID:    pr.AnalyticsFileID,
		}
	}

	// Enrich past rooms with peak concurrent & cumulative participant counts from
	// plugNmeet's MEETING_ANALYTICS artifact (DB joined_participants drops to 0 on room end).
	var wg sync.WaitGroup
	sem := make(chan struct{}, 5)
	for i := range items {
		if items[i].IsRunning {
			continue
		}
		artifactID := strings.TrimSpace(items[i].AnalyticsFileID)
		if artifactID == "" {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, aid string) {
			defer wg.Done()
			defer func() { <-sem }()
			stats, aErr := h.fetchPastRoomAnalytics(r.Context(), aid)
			if aErr != nil {
				log.Printf("[admin] load past room analytics room_id=%s artifact_id=%s failed: %v", items[idx].RoomID, aid, aErr)
				return
			}
			if stats != nil {
				items[idx].HasAnalytics = true
				items[idx].PeakParticipants = stats.PeakParticipants
				items[idx].TotalParticipants = stats.TotalParticipants
				items[idx].JoinedParticipants = stats.PeakParticipants
				items[idx].Participants = stats.Participants
			}
		}(i, artifactID)
	}
	wg.Wait()

	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"total": int64(res.TotalRooms),
			"from":  res.From,
			"limit": res.Limit,
			"rooms": items,
		},
	})
}

type adminRecordingItem struct {
	RecordID         string                 `json:"record_id"`
	RoomID           string                 `json:"room_id"`
	RoomSID          string                 `json:"room_sid"`
	RoomTitle        string                 `json:"room_title"`
	RoomStatus       string                 `json:"room_status"` // "active" | "ended"
	CreatedBy        string                 `json:"created_by,omitempty"`
	FilePath         string                 `json:"file_path"`
	FileSize         float64                `json:"file_size"`
	CreationTime     pnm.FlexInt64          `json:"creation_time"`
	RoomCreationTime pnm.FlexInt64          `json:"room_creation_time"`
	Metadata         *pnm.RecordingMetadata `json:"metadata,omitempty"`
}

func (h *AdminHandler) handleRecordings(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	q := r.URL.Query()
	from := parseUint32Query(q.Get("from"), 0)
	limit := parseUint32Query(q.Get("limit"), 20)
	if limit == 0 || limit > 100 {
		limit = 20
	}
	summaryOnly := q.Get("summary") == "1"

	var roomIDs []string
	if rid := strings.TrimSpace(q.Get("room_id")); rid != "" {
		roomIDs = []string{rid}
	}
	roomSID := strings.TrimSpace(q.Get("room_sid"))

	res, err := h.pnm.FetchRecordings(r.Context(), pnm.FetchRecordingsReq{
		RoomIDs: roomIDs,
		RoomSID: roomSID,
		From:    from,
		Limit:   limit,
		OrderBy: "DESC",
	})
	if err != nil {
		log.Printf("[admin] fetchRecordings failed: %v", err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "查询录制视频失败: " + err.Error()})
		return
	}

	activeBySID := make(map[string]*pnm.ActiveRoomInfo)
	activeByID := make(map[string]*pnm.ActiveRoomInfo)
	pastBySID := make(map[string]pnm.PastRoomInfo)
	pastByID := make(map[string]pnm.PastRoomInfo)
	redisMetaByID := make(map[string]*store.RoomHookMeta)

	if !summaryOnly && len(res.RecordingsList) > 0 {
		seenIDs := make(map[string]struct{}, len(res.RecordingsList))
		uniqueIDs := make([]string, 0, len(res.RecordingsList))
		for _, rec := range res.RecordingsList {
			if rec.RoomID == "" {
				continue
			}
			if _, ok := seenIDs[rec.RoomID]; !ok {
				seenIDs[rec.RoomID] = struct{}{}
				uniqueIDs = append(uniqueIDs, rec.RoomID)
			}
		}

		if activeRooms, aErr := h.pnm.GetActiveRoomsInfo(r.Context()); aErr == nil {
			for _, ar := range activeRooms {
				if ar == nil {
					continue
				}
				if ar.RoomInfo.SID != "" {
					activeBySID[ar.RoomInfo.SID] = ar
				}
				if ar.RoomInfo.RoomID != "" {
					activeByID[ar.RoomInfo.RoomID] = ar
				}
			}
		}

		if len(uniqueIDs) > 0 {
			if pastRes, pErr := h.pnm.FetchPastRooms(r.Context(), pnm.FetchPastRoomsReq{
				RoomIDs: uniqueIDs,
				From:    0,
				Limit:   100,
				OrderBy: "DESC",
			}); pErr == nil && pastRes != nil {
				for _, pr := range pastRes.RoomsList {
					if pr.RoomSID != "" {
						pastBySID[pr.RoomSID] = pr
					}
					if pr.RoomID != "" {
						if _, exists := pastByID[pr.RoomID]; !exists {
							pastByID[pr.RoomID] = pr
						}
					}
				}
			}

			if h.store != nil {
				for _, rid := range uniqueIDs {
					if meta, mErr := h.store.GetRoom(r.Context(), rid); mErr == nil && meta != nil {
						redisMetaByID[rid] = meta
					}
				}
			}
		}
	}

	items := make([]adminRecordingItem, 0, len(res.RecordingsList))
	var pageSizeMB float64
	for _, rec := range res.RecordingsList {
		pageSizeMB += rec.FileSize

		item := adminRecordingItem{
			RecordID:         rec.RecordID,
			RoomID:           rec.RoomID,
			RoomSID:          rec.RoomSID,
			RoomStatus:       "ended",
			FilePath:         rec.FilePath,
			FileSize:         rec.FileSize,
			CreationTime:     rec.CreationTime,
			RoomCreationTime: rec.RoomCreationTime,
			Metadata:         rec.Metadata,
		}

		// Match active room by exact SID first (so older recordings of a reused room_id stay "ended").
		var activeMatch *pnm.ActiveRoomInfo
		if rec.RoomSID != "" {
			activeMatch = activeBySID[rec.RoomSID]
		} else {
			activeMatch = activeByID[rec.RoomID]
		}
		if activeMatch != nil {
			item.RoomStatus = "active"
			item.RoomTitle = strings.TrimSpace(activeMatch.RoomInfo.RoomTitle)
		}

		if item.RoomTitle == "" && rec.RoomSID != "" {
			if pr, ok := pastBySID[rec.RoomSID]; ok {
				item.RoomTitle = strings.TrimSpace(pr.RoomTitle)
			}
		}
		if item.RoomTitle == "" {
			if pr, ok := pastByID[rec.RoomID]; ok {
				item.RoomTitle = strings.TrimSpace(pr.RoomTitle)
			}
		}
		if item.RoomTitle == "" && rec.Metadata != nil {
			item.RoomTitle = strings.TrimSpace(rec.Metadata.Title)
		}
		if meta := redisMetaByID[rec.RoomID]; meta != nil {
			if item.RoomTitle == "" {
				item.RoomTitle = strings.TrimSpace(meta.RoomTitle)
			}
			if meta.RoomSID == "" || rec.RoomSID == "" || meta.RoomSID == rec.RoomSID {
				item.CreatedBy = meta.CreatedBy
			}
		}

		items = append(items, item)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"total":        int64(res.TotalRecordings),
			"from":         res.From,
			"limit":        res.Limit,
			"page_size_mb": pageSizeMB,
			"recordings":   items,
		},
	})
}

func (h *AdminHandler) handleRecordingDownloadURL(w http.ResponseWriter, r *http.Request, adminUser string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	var req struct {
		RecordID string `json:"record_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请求格式错误"})
		return
	}
	req.RecordID = strings.TrimSpace(req.RecordID)
	if req.RecordID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "record_id 不能为空"})
		return
	}

	token, err := h.pnm.GetRecordingDownloadToken(r.Context(), req.RecordID)
	if err != nil {
		log.Printf("[admin-audit] user=%q ip=%s action=recording_download_url target=%s result=failed err=%v", adminUser, extractClientIP(r), req.RecordID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "获取录像链接失败: " + err.Error()})
		return
	}

	downloadURL := "/download/recording/" + url.PathEscape(token)
	log.Printf("[admin-audit] user=%q ip=%s action=recording_download_url target=%s result=ok", adminUser, extractClientIP(r), req.RecordID)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"record_id":    req.RecordID,
			"download_url": downloadURL,
		},
	})
}

func (h *AdminHandler) handleDeleteRecordings(w http.ResponseWriter, r *http.Request, adminUser string) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	var req struct {
		RecordID  string   `json:"record_id"`
		RecordIDs []string `json:"record_ids"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请求格式错误"})
		return
	}

	seen := make(map[string]struct{})
	ids := make([]string, 0, len(req.RecordIDs)+1)
	addID := func(raw string) {
		id := strings.TrimSpace(raw)
		if id == "" {
			return
		}
		if _, dup := seen[id]; dup {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	addID(req.RecordID)
	for _, id := range req.RecordIDs {
		addID(id)
	}
	if len(ids) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请至少选择一条录制视频"})
		return
	}

	deleted := make([]string, 0, len(ids))
	failed := make([]map[string]string, 0)
	ip := extractClientIP(r)
	for _, id := range ids {
		if err := h.pnm.DeleteRecording(r.Context(), id); err != nil {
			log.Printf("[admin-audit] user=%q ip=%s action=delete_recording target=%s result=failed err=%v", adminUser, ip, id, err)
			failed = append(failed, map[string]string{"record_id": id, "error": err.Error()})
			continue
		}
		log.Printf("[admin-audit] user=%q ip=%s action=delete_recording target=%s result=ok", adminUser, ip, id)
		deleted = append(deleted, id)
	}

	if len(deleted) == 0 {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"status": false,
			"msg":    "删除录制视频失败",
			"data": map[string]any{
				"deleted": deleted,
				"failed":  failed,
			},
		})
		return
	}

	msg := fmt.Sprintf("已删除 %d 条录制视频", len(deleted))
	if len(failed) > 0 {
		msg = fmt.Sprintf("已删除 %d 条，失败 %d 条", len(deleted), len(failed))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    msg,
		"data": map[string]any{
			"deleted": deleted,
			"failed":  failed,
		},
	})
}

func (h *AdminHandler) handleMonitorOverview(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	if h.monitor == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": false, "msg": "监控采集器未启动"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data":   h.monitor.Overview(),
	})
}

func (h *AdminHandler) handleMonitorHistory(w http.ResponseWriter, r *http.Request, _ string) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}
	if h.monitor == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": false, "msg": "监控采集器未启动"})
		return
	}
	rng := r.URL.Query().Get("range")
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data":   h.monitor.QueryHistory(rng),
	})
}

func (h *AdminHandler) issueSessionCookie(username string) (string, time.Time, error) {
	exp := h.now().UTC().Add(h.cfg.Admin.SessionTTL)
	raw, err := json.Marshal(adminSessionPayload{
		Username: username,
		Exp:      exp.Unix(),
	})
	if err != nil {
		return "", time.Time{}, err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	sig := h.signSession(encoded)
	return encoded + "." + sig, exp, nil
}

func (h *AdminHandler) authenticateRequest(r *http.Request) (string, bool) {
	cookie, err := r.Cookie(adminSessionCookieName)
	if err != nil || cookie == nil || cookie.Value == "" {
		return "", false
	}
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 2 {
		return "", false
	}
	expectedSig := h.signSession(parts[0])
	if subtle.ConstantTimeCompare([]byte(parts[1]), []byte(expectedSig)) != 1 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", false
	}
	var payload adminSessionPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", false
	}
	if payload.Username == "" || payload.Exp <= h.now().UTC().Unix() {
		return "", false
	}
	if subtle.ConstantTimeCompare([]byte(payload.Username), []byte(h.cfg.Admin.Username)) != 1 {
		return "", false
	}
	return payload.Username, true
}

func (h *AdminHandler) signSession(encodedPayload string) string {
	mac := hmac.New(sha256.New, h.signKey)
	mac.Write([]byte(encodedPayload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func verifyAdminPassword(input, configured string) bool {
	if configured == "" {
		return false
	}
	if strings.HasPrefix(configured, "sha256:") {
		expectedHex := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(configured, "sha256:")))
		sum := sha256.Sum256([]byte(input))
		actualHex := hex.EncodeToString(sum[:])
		return subtle.ConstantTimeCompare([]byte(actualHex), []byte(expectedHex)) == 1
	}
	return subtle.ConstantTimeCompare([]byte(input), []byte(configured)) == 1
}

func (h *AdminHandler) checkLoginLockout(ip string) time.Duration {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()

	now := h.now()
	att, ok := h.loginFail[ip]
	if !ok {
		return 0
	}
	if now.Before(att.lockedUntil) {
		return att.lockedUntil.Sub(now)
	}
	if now.Sub(att.windowStart) > adminLockoutWindow {
		delete(h.loginFail, ip)
	}
	return 0
}

func (h *AdminHandler) recordLoginFailure(ip string) {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()

	now := h.now()
	if len(h.loginFail) > 1000 {
		for k, v := range h.loginFail {
			if !now.Before(v.lockedUntil) && now.Sub(v.windowStart) > adminLockoutWindow {
				delete(h.loginFail, k)
			}
		}
	}
	att, ok := h.loginFail[ip]
	if !ok || now.Sub(att.windowStart) > adminLockoutWindow {
		att = &loginAttempt{windowStart: now}
		h.loginFail[ip] = att
	}
	att.count++
	if att.count >= adminMaxLoginFailures {
		att.lockedUntil = now.Add(adminLockoutWindow)
	}
}

func (h *AdminHandler) clearLoginFailures(ip string) {
	h.loginMu.Lock()
	defer h.loginMu.Unlock()
	delete(h.loginFail, ip)
}

func isHTTPSRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func parseUint32Query(raw string, def uint32) uint32 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	v, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return def
	}
	return uint32(v)
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
