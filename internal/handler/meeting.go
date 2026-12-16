package handler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"plugnmeet-oa-ext/internal/auth"
	"plugnmeet-oa-ext/internal/config"
	"plugnmeet-oa-ext/internal/oa"
	"plugnmeet-oa-ext/internal/pnm"
	"plugnmeet-oa-ext/internal/store"
)

var validIDPattern = regexp.MustCompile(`^[a-zA-Z0-9-_]+$`)

// voluntaryLeaveGraceWindow tolerates LiveKit/PlugNmeet participant removal lag
// immediately after a host clicks "Leave meeting" and quickly starts a new one.
const voluntaryLeaveGraceWindow = 15 * time.Second

type MeetingHandler struct {
	cfg                 *config.Config
	pnm                 pnm.Client
	store               store.RoomStore
	now                 func() time.Time
	mobileCreateLimiter *ipRateLimiter
}

func NewMeetingHandler(cfg *config.Config, pnmClient pnm.Client, roomStore store.RoomStore) *MeetingHandler {
	return &MeetingHandler{
		cfg:                 cfg,
		pnm:                 pnmClient,
		store:               roomStore,
		now:                 time.Now,
		mobileCreateLimiter: newIPRateLimiter(),
	}
}

type CreateMeetingReq struct {
	RoomID               string   `json:"room_id"`
	OAMeetingID          string   `json:"oa_meeting_id,omitempty"`
	RoomTitle            string   `json:"room_title"`
	RoomType             string   `json:"room_type,omitempty"` // "meeting" (default) | "live"
	WelcomeMessage       string   `json:"welcome_message,omitempty"`
	EmptyTimeout         uint32   `json:"empty_timeout,omitempty"`
	MaxParticipants      uint32   `json:"max_participants,omitempty"`
	RoomDuration         uint64   `json:"room_duration,omitempty"`
	EnableCloudRecording bool     `json:"enable_cloud_recording,omitempty"`
	AutoCloudRecording   bool     `json:"auto_cloud_recording,omitempty"`
	WebhookURL           string   `json:"webhook_url,omitempty"`
	InviteHookURL        string   `json:"invite_hook_url,omitempty"`
	LogoutURL            string   `json:"logout_url,omitempty"`
	Host                 HostInfo `json:"host"`
}

type HostInfo struct {
	UserID     string          `json:"user_id"`
	ExUserID   string          `json:"ex_user_id,omitempty"`
	Name       string          `json:"name"`
	ProfilePic string          `json:"profile_pic,omitempty"`
	HeadPhoto  string          `json:"headphoto,omitempty"`
	ClientType json.RawMessage `json:"client_type,omitempty"`
}

func parseClientType(raw json.RawMessage) (int32, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return pnm.ClientTypeWeb, nil
	}
	var num int32
	if err := json.Unmarshal([]byte(trimmed), &num); err == nil {
		if num == pnm.ClientTypeWeb || num == pnm.ClientTypeHybridWeb {
			return num, nil
		}
		return 0, fmt.Errorf("host.client_type must be 0 (WEB) or 1 (HYBRID_WEB), got %d", num)
	}
	var s string
	if err := json.Unmarshal([]byte(trimmed), &s); err == nil {
		switch strings.ToUpper(strings.TrimSpace(s)) {
		case "", "0", "WEB", "STANDARD_WEB":
			return pnm.ClientTypeWeb, nil
		case "1", "HYBRID_WEB", "HYBRID":
			return pnm.ClientTypeHybridWeb, nil
		default:
			return 0, fmt.Errorf("host.client_type must be WEB or HYBRID_WEB, got %q", s)
		}
	}
	return 0, fmt.Errorf("host.client_type has invalid format")
}

func (h *MeetingHandler) HandleCreateMeeting(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "failed to read request body"})
		return
	}

	if !auth.VerifyHMAC(
		h.cfg.PlugNmeet.APIKey,
		h.cfg.PlugNmeet.Secret,
		r.Header.Get("API-KEY"),
		r.Header.Get("HASH-SIGNATURE"),
		rawBody,
	) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"status": false,
			"msg":    "invalid API-KEY or HASH-SIGNATURE",
		})
		return
	}

	var req CreateMeetingReq
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "invalid JSON body"})
		return
	}

	if err := validateCreateReq(&req, h.cfg.OA.AllowedHookHosts); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	hookParams, err := oa.ExtractHookURLParams(req.InviteHookURL, h.cfg.OA.AllowedHookHosts)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	if h.cfg.Meeting.IsSingleActiveRoomPerHost() {
		if conflict, cErr := h.findHostActiveConflict(r.Context(), req.RoomID, req.Host); cErr != nil {
			log.Printf("[create] room_id=%s host=%s active room conflict check failed: %v", req.RoomID, req.Host.UserID, cErr)
			writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验当前进行中会议状态失败"})
			return
		} else if conflict != nil {
			title := conflict.RoomTitle
			if title == "" {
				title = conflict.RoomID
			}
			if h.cfg.Meeting.GetHostConflictAction() == "rejoin" {
				token, joinURL, tErr := h.mintHostJoinToken(r.Context(), conflict.RoomID, req.Host)
				if tErr != nil {
					log.Printf("[create] rejoin room_id=%s host=%s getJoinToken failed: %v", conflict.RoomID, req.Host.UserID, tErr)
					writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": tErr.Error()})
					return
				}
				if conflict.Meta != nil && clearVoluntaryLeave(conflict.Meta, req.Host) {
					updated := cloneMetaWithoutHostLeave(conflict.Meta, req.Host)
					if sErr := h.store.SaveRoom(r.Context(), updated); sErr != nil {
						log.Printf("[create] rejoin clear voluntary leave failed room_id=%s: %v", conflict.RoomID, sErr)
					}
				}
				log.Printf("[create] rejoined existing_room_id=%s requested_room_id=%s host=%s existing_title=%q",
					conflict.RoomID, req.RoomID, req.Host.UserID, title)
				writeJSON(w, http.StatusOK, map[string]any{
					"status": true,
					"msg":    "success",
					"data": map[string]any{
						"room_id":       conflict.RoomID,
						"sid":           conflict.SID,
						"oa_meeting_id": conflict.OAMeetingID,
						"room_title":    title,
						"rejoined":      true,
						"access_token":  token,
						"join_url":      joinURL,
					},
				})
				return
			}
			log.Printf("[create] blocked room_id=%s host=%s existing_room_id=%s existing_title=%q",
				req.RoomID, req.Host.UserID, conflict.RoomID, title)
			writeJSON(w, http.StatusOK, map[string]any{
				"status": false,
				"code":   "HOST_HAS_ACTIVE_MEETING",
				"msg":    fmt.Sprintf("您当前有进行中的会议《%s》，请先返回或结束原会议后再新建", title),
				"data": map[string]any{
					"room_id":       conflict.RoomID,
					"sid":           conflict.SID,
					"room_title":    conflict.RoomTitle,
					"oa_meeting_id": conflict.OAMeetingID,
				},
			})
			return
		}
	}

	pnmReq := buildPNMCreateReq(&req)
	roomInfo, err := h.pnm.CreateRoom(r.Context(), pnmReq)
	if err != nil {
		log.Printf("[create] room_id=%s create room failed: %v", req.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	hookMeta := store.RoomHookMeta{
		RoomID:        roomInfo.RoomID,
		OAMeetingID:   strings.TrimSpace(req.OAMeetingID),
		RoomSID:       roomInfo.SID,
		RoomTitle:     req.RoomTitle,
		InviteHookURL: hookParams.CleanURL,
		JGBH:          hookParams.JGBH,
		PTURL:         hookParams.PTURL,
		CreatedBy:     req.Host.UserID,
		CreatedAt:     h.now().UTC().Unix(),
		EmptyTimeout:  pnmReq.EmptyTimeout,
	}
	// Preserve previously stored dynamic hook parameters (and same-SID share_code)
	// on idempotent room re-creation; newly provided non-empty values still win.
	if existing, gErr := h.store.GetRoom(r.Context(), roomInfo.RoomID); gErr == nil && existing != nil {
		if hookMeta.InviteHookURL == "" {
			hookMeta.InviteHookURL = existing.InviteHookURL
		}
		if hookMeta.JGBH == "" {
			hookMeta.JGBH = existing.JGBH
		}
		if hookMeta.PTURL == "" {
			hookMeta.PTURL = existing.PTURL
		}
		if hookMeta.OAMeetingID == "" {
			hookMeta.OAMeetingID = existing.OAMeetingID
		}
		if existing.ShareCode != "" && (roomInfo.SID == "" || existing.RoomSID == roomInfo.SID) {
			hookMeta.ShareCode = existing.ShareCode
		}
		if len(existing.VoluntarilyLeftUsers) > 0 && (roomInfo.SID == "" || existing.RoomSID == roomInfo.SID) {
			preserved := cloneMetaWithoutHostLeave(existing, req.Host)
			hookMeta.VoluntarilyLeftUsers = preserved.VoluntarilyLeftUsers
		}
	}
	if err := h.store.SaveRoom(r.Context(), hookMeta); err != nil {
		log.Printf("[create] room_id=%s save redis hook meta failed: %v", req.RoomID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "failed to persist meeting hook metadata"})
		return
	}

	token, joinURL, err := h.mintHostJoinToken(r.Context(), roomInfo.RoomID, req.Host)
	if err != nil {
		log.Printf("[create] room_id=%s getJoinToken failed: %v", req.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	log.Printf("[create] ok room_id=%s oa_meeting_id=%s raw_invite_hook_url=%q invite_hook_url=%q jgbh=%q pt_url=%q",
		roomInfo.RoomID, hookMeta.OAMeetingID, strings.TrimSpace(req.InviteHookURL), hookMeta.InviteHookURL, hookMeta.JGBH, hookMeta.PTURL)

	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"room_id":      roomInfo.RoomID,
			"sid":          roomInfo.SID,
			"access_token": token,
			"join_url":     joinURL,
		},
	})
}

func (h *MeetingHandler) mintHostJoinToken(ctx context.Context, roomID string, host HostInfo) (string, string, error) {
	exUserID := strings.TrimSpace(host.ExUserID)
	if exUserID == "" {
		exUserID = host.UserID
	}
	hostProfilePic := strings.TrimSpace(host.ProfilePic)
	if hostProfilePic == "" {
		hostProfilePic = strings.TrimSpace(host.HeadPhoto)
	}
	clientType, err := parseClientType(host.ClientType)
	if err != nil {
		return "", "", err
	}
	token, err := h.pnm.GetJoinToken(ctx, pnm.GetJoinTokenReq{
		RoomID: roomID,
		UserInfo: pnm.UserInfo{
			Name:       host.Name,
			UserID:     host.UserID,
			IsAdmin:    true,
			ClientType: clientType,
			UserMetadata: &pnm.UserMetadata{
				ExUserID:   exUserID,
				ProfilePic: hostProfilePic,
			},
		},
	})
	if err != nil {
		return "", "", err
	}
	joinURL := fmt.Sprintf("/?access_token=%s", url.QueryEscape(token))
	if h.cfg.PlugNmeet.PublicBaseURL != "" {
		joinURL = h.cfg.PlugNmeet.PublicBaseURL + joinURL
	}
	return token, joinURL, nil
}

type hostActiveConflict struct {
	RoomID      string
	SID         string
	RoomTitle   string
	OAMeetingID string
	Meta        *store.RoomHookMeta
}

func (h *MeetingHandler) findHostActiveConflict(ctx context.Context, targetRoomID string, host HostInfo) (*hostActiveConflict, error) {
	rooms, err := h.pnm.GetActiveRoomsInfo(ctx)
	if err != nil {
		return nil, err
	}

	hostID := strings.TrimSpace(host.UserID)
	hostExID := strings.TrimSpace(host.ExUserID)
	matchesHost := func(id string) bool {
		id = strings.TrimSpace(id)
		if id == "" {
			return false
		}
		return id == hostID || (hostExID != "" && id == hostExID)
	}

	for _, r := range rooms {
		if r == nil || r.RoomInfo.RoomID == "" || r.RoomInfo.RoomID == targetRoomID {
			continue
		}

		var meta *store.RoomHookMeta
		if m, gErr := h.store.GetRoom(ctx, r.RoomInfo.RoomID); gErr == nil {
			meta = m
		}

		isCreator := meta != nil && matchesHost(meta.CreatedBy)
		isOnlineAdmin := r.HasAdminUser(hostID) || (hostExID != "" && r.HasAdminUser(hostExID))
		if !isCreator && !isOnlineAdmin {
			continue
		}
		// If this specific host voluntarily clicked "Leave only", allow starting
		// a brand-new meeting once offline, or within the short grace window to
		// tolerate LiveKit participant-disconnect propagation delay.
		if leftAt := voluntaryLeaveTimestamp(meta, hostID, hostExID); leftAt > 0 {
			withinGrace := h.now().UTC().Unix()-leftAt <= int64(voluntaryLeaveGraceWindow.Seconds())
			if !isOnlineAdmin || withinGrace {
				continue
			}
		}

		conflict := &hostActiveConflict{
			RoomID:    r.RoomInfo.RoomID,
			SID:       r.RoomInfo.SID,
			RoomTitle: strings.TrimSpace(r.RoomInfo.RoomTitle),
			Meta:      meta,
		}
		if meta != nil {
			conflict.OAMeetingID = meta.OAMeetingID
			if conflict.RoomTitle == "" {
				conflict.RoomTitle = strings.TrimSpace(meta.RoomTitle)
			}
		}
		return conflict, nil
	}
	return nil, nil
}

func voluntaryLeaveTimestamp(meta *store.RoomHookMeta, hostID, hostExID string) int64 {
	if meta == nil || len(meta.VoluntarilyLeftUsers) == 0 {
		return 0
	}
	var latest int64
	if hostID != "" {
		if ts := meta.VoluntarilyLeftUsers[hostID]; ts > latest {
			latest = ts
		}
	}
	if hostExID != "" {
		if ts := meta.VoluntarilyLeftUsers[hostExID]; ts > latest {
			latest = ts
		}
	}
	return latest
}

func clearVoluntaryLeave(meta *store.RoomHookMeta, host HostInfo) bool {
	if meta == nil || len(meta.VoluntarilyLeftUsers) == 0 {
		return false
	}
	hostID := strings.TrimSpace(host.UserID)
	hostExID := strings.TrimSpace(host.ExUserID)
	if hostID != "" {
		if _, ok := meta.VoluntarilyLeftUsers[hostID]; ok {
			return true
		}
	}
	if hostExID != "" {
		if _, ok := meta.VoluntarilyLeftUsers[hostExID]; ok {
			return true
		}
	}
	return false
}

func cloneMetaWithoutHostLeave(meta *store.RoomHookMeta, host HostInfo) store.RoomHookMeta {
	updated := *meta
	if len(meta.VoluntarilyLeftUsers) == 0 {
		updated.VoluntarilyLeftUsers = nil
		return updated
	}
	hostID := strings.TrimSpace(host.UserID)
	hostExID := strings.TrimSpace(host.ExUserID)
	copied := make(map[string]int64, len(meta.VoluntarilyLeftUsers))
	for uid, ts := range meta.VoluntarilyLeftUsers {
		if (hostID != "" && uid == hostID) || (hostExID != "" && uid == hostExID) {
			continue
		}
		copied[uid] = ts
	}
	if len(copied) == 0 {
		updated.VoluntarilyLeftUsers = nil
	} else {
		updated.VoluntarilyLeftUsers = copied
	}
	return updated
}

func validateCreateReq(req *CreateMeetingReq, allowedHookHosts []string) error {
	req.RoomID = strings.TrimSpace(req.RoomID)
	req.RoomTitle = strings.TrimSpace(req.RoomTitle)
	req.Host.UserID = strings.TrimSpace(req.Host.UserID)
	req.Host.Name = strings.TrimSpace(req.Host.Name)
	req.RoomType = strings.ToLower(strings.TrimSpace(req.RoomType))
	if req.RoomType == "" {
		req.RoomType = "meeting"
	}

	if req.RoomID == "" || !validIDPattern.MatchString(req.RoomID) {
		return fmt.Errorf("room_id is required and must match ^[a-zA-Z0-9-_]+$")
	}
	if req.RoomTitle == "" {
		return fmt.Errorf("room_title is required")
	}
	if req.RoomType != "meeting" && req.RoomType != "live" {
		return fmt.Errorf("room_type must be 'meeting' or 'live'")
	}
	if req.Host.UserID == "" || !validIDPattern.MatchString(req.Host.UserID) {
		return fmt.Errorf("host.user_id is required and must match ^[a-zA-Z0-9-_]+$")
	}
	if req.Host.Name == "" {
		return fmt.Errorf("host.name is required")
	}
	if _, err := parseClientType(req.Host.ClientType); err != nil {
		return err
	}
	if strings.TrimSpace(req.InviteHookURL) != "" {
		if err := oa.ValidateHookURL(req.InviteHookURL, allowedHookHosts); err != nil {
			return fmt.Errorf("invalid invite_hook_url: %w", err)
		}
	}
	return nil
}

func buildPNMCreateReq(req *CreateMeetingReq) pnm.CreateRoomReq {
	isLive := req.RoomType == "live"
	features := pnm.RoomCreateFeatures{
		AllowWebcams:     true,
		MuteOnStart:      isLive,
		AllowScreenShare: !isLive,
		AdminOnlyWebcams: isLive,
		RoomDuration:     req.RoomDuration,
		EnableAnalytics:  true,
		WaitingRoomFeatures: &pnm.WaitingRoomFeatures{
			IsActive: false,
		},
	}

	if req.EnableCloudRecording || req.AutoCloudRecording {
		features.RecordingFeatures = &pnm.RecordingFeatures{
			IsAllow:                  true,
			IsAllowCloud:             true,
			IsAllowLocal:             false,
			EnableAutoCloudRecording: req.AutoCloudRecording,
		}
	}

	var lockSettings *pnm.DefaultLockSettings
	if isLive {
		t := true
		lockSettings = &pnm.DefaultLockSettings{
			LockMicrophone:    &t,
			LockWebcam:        &t,
			LockScreenSharing: &t,
			LockWhiteboard:    &t,
			LockSharedNotepad: &t,
		}
	}

	extraData := map[string]string{
		"oa_type": req.RoomType,
	}
	if req.OAMeetingID != "" {
		extraData["oa_meeting_id"] = strings.TrimSpace(req.OAMeetingID)
	}

	// plugNmeet-server enforces empty_timeout >= 120s and falls back to 1800s (30m)
	// if omitted or < 120s. Default to 300s (5m) when caller does not specify one.
	emptyTimeout := req.EmptyTimeout
	if emptyTimeout < 120 {
		emptyTimeout = 300
	}

	return pnm.CreateRoomReq{
		RoomID:          req.RoomID,
		EmptyTimeout:    emptyTimeout,
		MaxParticipants: req.MaxParticipants,
		Metadata: pnm.RoomMetadata{
			RoomTitle:           req.RoomTitle,
			WelcomeMessage:      strings.TrimSpace(req.WelcomeMessage),
			WebhookURL:          strings.TrimSpace(req.WebhookURL),
			LogoutURL:           strings.TrimSpace(req.LogoutURL),
			RoomFeatures:        features,
			DefaultLockSettings: lockSettings,
			ExtraData:           extraData,
		},
	}
}

func writeJSON(w http.ResponseWriter, statusCode int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(v)
}

type mobileCreateReq struct {
	Passcode             string          `json:"passcode"`
	UserID               string          `json:"user_id,omitempty"`
	Name                 string          `json:"name"`
	RoomTitle            string          `json:"room_title,omitempty"`
	ClientType           json.RawMessage `json:"client_type,omitempty"`
	EnableCloudRecording bool            `json:"enable_cloud_recording,omitempty"`
}

func generateNumericRoomID() (string, error) {
	// 9-digit meeting number (100000000 - 999999999), easy to dictate and enter.
	n, err := rand.Int(rand.Reader, big.NewInt(900000000))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%09d", n.Int64()+100000000), nil
}

func generateMobileUserID() (string, error) {
	buf := make([]byte, 5)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "mobile_" + hex.EncodeToString(buf), nil
}

// HandleMobileCreateMeeting allows the standalone mobile app to create a quick
// meeting authenticated by meeting.mobile_passcode (never exposing API secrets).
func (h *MeetingHandler) HandleMobileCreateMeeting(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	configuredPasscode := strings.TrimSpace(h.cfg.Meeting.MobilePasscode)
	if configuredPasscode == "" {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "服务端未启用移动端快捷发起会议"})
		return
	}

	ip := extractClientIP(r)
	if h.mobileCreateLimiter != nil && !h.mobileCreateLimiter.allow(ip, 10, h.now()) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"status": false, "msg": "请求过于频繁，请稍后再试"})
		return
	}

	rawBody, err := io.ReadAll(io.LimitReader(r.Body, 32*1024))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "读取请求体失败"})
		return
	}
	var req mobileCreateReq
	if err := json.Unmarshal(rawBody, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请求体 JSON 格式错误"})
		return
	}

	if !verifyAdminPassword(strings.TrimSpace(req.Passcode), configuredPasscode) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"status": false, "msg": "企业口令不正确"})
		return
	}

	name := strings.TrimSpace(req.Name)
	if n := utf8.RuneCountInString(name); n == 0 || n > maxGuestNameRunes {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请输入 1-32 位有效姓名"})
		return
	}

	userID := strings.TrimSpace(req.UserID)
	if userID == "" {
		uid, gErr := generateMobileUserID()
		if gErr != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "生成用户标识失败"})
			return
		}
		userID = uid
	} else if !validIDPattern.MatchString(userID) {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "user_id 格式不合法"})
		return
	}

	clientType := pnm.ClientTypeHybridWeb
	if len(strings.TrimSpace(string(req.ClientType))) > 0 {
		parsed, cErr := parseClientType(req.ClientType)
		if cErr != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": cErr.Error()})
			return
		}
		clientType = parsed
	}
	ctRaw, _ := json.Marshal(clientType)

	roomTitle := strings.TrimSpace(req.RoomTitle)
	if roomTitle == "" {
		roomTitle = name + "的快速会议"
	}

	host := HostInfo{
		UserID:     userID,
		ExUserID:   userID,
		Name:       name,
		ClientType: ctRaw,
	}

	buildShareURL := func(roomID, code string) string {
		if code == "" {
			return ""
		}
		p := fmt.Sprintf("/assets/join.html?room_id=%s&code=%s", url.QueryEscape(roomID), url.QueryEscape(code))
		if h.cfg.PlugNmeet.PublicBaseURL != "" {
			return h.cfg.PlugNmeet.PublicBaseURL + p
		}
		return p
	}

	// Reuse single-active-room rejoin/block logic cleanly
	if h.cfg.Meeting.IsSingleActiveRoomPerHost() {
		conflict, cErr := h.findHostActiveConflict(r.Context(), "", host)
		if cErr != nil {
			log.Printf("[mobile-create] host=%s conflict check failed: %v", userID, cErr)
			writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验当前进行中会议状态失败"})
			return
		}
		if conflict != nil {
			title := conflict.RoomTitle
			if title == "" {
				title = conflict.RoomID
			}
			if h.cfg.Meeting.GetHostConflictAction() == "rejoin" {
				token, joinURL, tErr := h.mintHostJoinToken(r.Context(), conflict.RoomID, host)
				if tErr != nil {
					writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": tErr.Error()})
					return
				}
				shareCode := ""
				if conflict.Meta != nil {
					shareCode = strings.TrimSpace(conflict.Meta.ShareCode)
				}
				if conflict.Meta != nil && (clearVoluntaryLeave(conflict.Meta, host) || shareCode == "") {
					updated := cloneMetaWithoutHostLeave(conflict.Meta, host)
					if shareCode == "" {
						if code, gErr := generateShareCode(); gErr == nil {
							updated.ShareCode = code
							shareCode = code
						}
					}
					_ = h.store.SaveRoom(r.Context(), updated)
				}
				log.Printf("[mobile-create] rejoined room_id=%s host=%s ip=%s", conflict.RoomID, userID, ip)
				writeJSON(w, http.StatusOK, map[string]any{
					"status": true,
					"msg":    "success",
					"data": map[string]any{
						"room_id":      conflict.RoomID,
						"sid":          conflict.SID,
						"room_title":   title,
						"share_code":   shareCode,
						"share_url":    buildShareURL(conflict.RoomID, shareCode),
						"rejoined":     true,
						"access_token": token,
						"join_url":     joinURL,
					},
				})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"status": false,
				"code":   "HOST_HAS_ACTIVE_MEETING",
				"msg":    fmt.Sprintf("您当前有进行中的会议《%s》，请先返回或结束原会议后再新建", title),
				"data": map[string]any{
					"room_id":    conflict.RoomID,
					"sid":        conflict.SID,
					"room_title": title,
				},
			})
			return
		}
	}

	roomID, err := generateNumericRoomID()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "生成会议号失败"})
		return
	}
	createReq := CreateMeetingReq{
		RoomID:               roomID,
		RoomTitle:            roomTitle,
		RoomType:             "meeting",
		EnableCloudRecording: req.EnableCloudRecording,
		Host:                 host,
	}
	pnmReq := buildPNMCreateReq(&createReq)
	roomInfo, err := h.pnm.CreateRoom(r.Context(), pnmReq)
	if err != nil {
		log.Printf("[mobile-create] room_id=%s create room failed: %v", roomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	shareCode, _ := generateShareCode()
	hookMeta := store.RoomHookMeta{
		RoomID:       roomInfo.RoomID,
		RoomSID:      roomInfo.SID,
		RoomTitle:    roomTitle,
		ShareCode:    shareCode,
		CreatedBy:    userID,
		CreatedAt:    h.now().UTC().Unix(),
		EmptyTimeout: pnmReq.EmptyTimeout,
	}
	if err := h.store.SaveRoom(r.Context(), hookMeta); err != nil {
		log.Printf("[mobile-create] room_id=%s save meta failed: %v", roomInfo.RoomID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "保存会议信息失败"})
		return
	}

	token, joinURL, err := h.mintHostJoinToken(r.Context(), roomInfo.RoomID, host)
	if err != nil {
		log.Printf("[mobile-create] room_id=%s getJoinToken failed: %v", roomInfo.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	log.Printf("[mobile-create] ok room_id=%s host=%s client_type=%d ip=%s", roomInfo.RoomID, userID, clientType, ip)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"room_id":      roomInfo.RoomID,
			"sid":          roomInfo.SID,
			"room_title":   roomTitle,
			"share_code":   shareCode,
			"share_url":    buildShareURL(roomInfo.RoomID, shareCode),
			"rejoined":     false,
			"access_token": token,
			"join_url":     joinURL,
		},
	})
}
