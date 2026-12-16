package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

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
	cfg   *config.Config
	pnm   pnm.Client
	store store.RoomStore
	now   func() time.Time
}

func NewMeetingHandler(cfg *config.Config, pnmClient pnm.Client, roomStore store.RoomStore) *MeetingHandler {
	return &MeetingHandler{
		cfg:   cfg,
		pnm:   pnmClient,
		store: roomStore,
		now:   time.Now,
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
