package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"plugnmeet-oa-ext/internal/auth"
	"plugnmeet-oa-ext/internal/config"
	"plugnmeet-oa-ext/internal/oa"
	"plugnmeet-oa-ext/internal/pnm"
	"plugnmeet-oa-ext/internal/store"
)

const (
	maxInviteesPerRequest = 200
	maxAvatarLookupUsers  = 100
	avatarCacheTTL        = 24 * time.Hour
	avatarNegativeTTL     = 15 * time.Minute
	avatarLookupTimeout   = 8 * time.Second
	avatarLookupMaxConc   = 4
)

type avatarCacheStore interface {
	GetUserAvatars(ctx context.Context, scope string, userIDs []string) (map[string]string, error)
	SetUserAvatars(ctx context.Context, scope string, avatars map[string]string, ttl time.Duration) error
}

type avatarInflightCall struct {
	done chan struct{}
	res  *oa.OrgQueryResult
	err  error
}

type ClientHandler struct {
	cfg           *config.Config
	pnm           pnm.Client
	oa            oa.Client
	store         store.RoomStore
	now           func() time.Time
	infoLimiter   *ipRateLimiter
	joinLimiter   *ipRateLimiter
	shareMu       sync.Mutex
	avatarFlightMu sync.Mutex
	avatarFlight   map[string]*avatarInflightCall
}

func NewClientHandler(cfg *config.Config, pnmClient pnm.Client, oaClient oa.Client, roomStore store.RoomStore) *ClientHandler {
	return &ClientHandler{
		cfg:         cfg,
		pnm:         pnmClient,
		oa:          oaClient,
		store:       roomStore,
		now:         time.Now,
		infoLimiter: newIPRateLimiter(),
		joinLimiter: newIPRateLimiter(),
	}
}

func (h *ClientHandler) verifyClientJWT(r *http.Request) (*auth.Claims, error) {
	return auth.VerifyPlugNmeetToken(
		h.cfg.PlugNmeet.APIKey,
		h.cfg.PlugNmeet.Secret,
		r.Header.Get("Authorization"),
		h.now(),
	)
}

func (h *ClientHandler) HandleOrgTree(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	claims, err := h.verifyClientJWT(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	activeRoom, err := h.pnm.GetActiveRoomInfo(r.Context(), claims.RoomID)
	if err != nil {
		if errors.Is(err, pnm.ErrRoomNotActive) {
			writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "会议未在进行中"})
			return
		}
		log.Printf("[org] room_id=%s getActiveRoomInfo failed: %v", claims.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验会议状态失败"})
		return
	}
	if !activeRoom.HasUser(claims.UserID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "当前用户不在会议中"})
		return
	}

	roomJGBH := ""
	roomPTURL := ""
	if roomMeta, mErr := h.store.GetRoom(r.Context(), claims.RoomID); mErr != nil {
		log.Printf("[org] room_id=%s read redis hook meta failed, falling back to config default: %v", claims.RoomID, mErr)
	} else if roomMeta != nil {
		roomJGBH = strings.TrimSpace(roomMeta.JGBH)
		roomPTURL = strings.TrimSpace(roomMeta.PTURL)
	}

	deptID := strings.TrimSpace(r.URL.Query().Get("dept_id"))
	keyword := strings.TrimSpace(r.URL.Query().Get("keyword"))

	orgRes, err := h.oa.QueryOrg(r.Context(), oa.OrgQueryParams{
		OperatorUserID: claims.UserID,
		DeptID:         deptID,
		Keyword:        keyword,
		JGBH:           roomJGBH,
		PTURL:          roomPTURL,
	})
	if err != nil {
		log.Printf("[org] room_id=%s user_id=%s jgbh=%q pt_url=%q query OA org failed: %v", claims.RoomID, claims.UserID, roomJGBH, roomPTURL, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "获取组织架构失败"})
		return
	}

	for i := range orgRes.Users {
		orgRes.Users[i].InRoom = activeRoom.HasUser(orgRes.Users[i].UserID)
	}

	h.cacheOrgUserAvatars(r.Context(), h.avatarScope(roomJGBH), orgRes.Users)

	effectiveJGBH := roomJGBH
	if effectiveJGBH == "" && h.cfg.OA.OrgMode == "jby" {
		effectiveJGBH = h.cfg.OA.JBY.JGBH + "(default)"
	}
	effectivePTURL := roomPTURL
	if effectivePTURL == "" {
		effectivePTURL = "default"
	}
	log.Printf("[org] ok room_id=%s user_id=%s dept_id=%q keyword=%q jgbh=%s pt_url=%s users=%d depts=%d",
		claims.RoomID, claims.UserID, deptID, keyword, effectiveJGBH, effectivePTURL, len(orgRes.Users), len(orgRes.Departments))

	// Top-level "users" directly matches plugNmeet-client inviteService.ts normalizeCandidates().
	writeJSON(w, http.StatusOK, map[string]any{
		"status":      true,
		"msg":         "success",
		"users":       orgRes.Users,
		"departments": orgRes.Departments,
	})
}

type InviteReq struct {
	RoomSID   string `json:"room_sid,omitempty"`
	RoomTitle string `json:"room_title,omitempty"`
	Inviter   *struct {
		ExUserID string `json:"ex_user_id,omitempty"`
	} `json:"inviter,omitempty"`
	Invitees []oa.InviteeInfo `json:"invitees"`
}

func (h *ClientHandler) HandleInvite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	claims, err := h.verifyClientJWT(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "failed to read request body"})
		return
	}
	var req InviteReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "invalid JSON body"})
		return
	}

	if len(req.Invitees) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请选择至少一位参会者"})
		return
	}
	if len(req.Invitees) > maxInviteesPerRequest {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"status": false,
			"msg":    fmt.Sprintf("单次最多邀请 %d 位参会者", maxInviteesPerRequest),
		})
		return
	}

	activeRoom, err := h.pnm.GetActiveRoomInfo(r.Context(), claims.RoomID)
	if err != nil {
		if errors.Is(err, pnm.ErrRoomNotActive) {
			writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "会议未在进行中"})
			return
		}
		log.Printf("[invite] room_id=%s getActiveRoomInfo failed: %v", claims.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验会议状态失败"})
		return
	}
	if !activeRoom.HasUser(claims.UserID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "当前用户不在会议中"})
		return
	}

	// Deduplicate invitees and filter out participants who are already in the room.
	seen := make(map[string]struct{}, len(req.Invitees))
	toInvite := make([]oa.InviteeInfo, 0, len(req.Invitees))
	alreadyInRoom := make([]string, 0)
	for _, item := range req.Invitees {
		uid := strings.TrimSpace(item.UserID)
		name := strings.TrimSpace(item.Name)
		if uid == "" || name == "" {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}

		if activeRoom.HasUser(uid) {
			alreadyInRoom = append(alreadyInRoom, uid)
			continue
		}
		toInvite = append(toInvite, oa.InviteeInfo{
			UserID:     uid,
			Name:       name,
			Department: strings.TrimSpace(item.Department),
		})
	}

	if len(toInvite) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"status": true,
			"msg":    "所选人员均已在会议中",
			"data": map[string]any{
				"invited":         []string{},
				"already_in_room": alreadyInRoom,
			},
		})
		return
	}

	roomMeta, err := h.store.GetRoom(r.Context(), claims.RoomID)
	if err != nil {
		log.Printf("[invite] room_id=%s read redis hook meta failed: %v", claims.RoomID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "读取会议回调配置失败"})
		return
	}

	hookURL := strings.TrimSpace(h.cfg.OA.DefaultInviteHookURL)
	oaMeetingID := ""
	roomJGBH := ""
	roomTitle := activeRoom.RoomInfo.RoomTitle
	if roomMeta != nil {
		if roomMeta.InviteHookURL != "" {
			hookURL = roomMeta.InviteHookURL
		}
		oaMeetingID = roomMeta.OAMeetingID
		roomJGBH = strings.TrimSpace(roomMeta.JGBH)
		if roomTitle == "" {
			roomTitle = roomMeta.RoomTitle
		}
	}
	if roomTitle == "" {
		roomTitle = strings.TrimSpace(req.RoomTitle)
	}
	if hookURL == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "当前会议未配置邀请通知回调地址"})
		return
	}

	exUserID := claims.UserID
	for _, p := range activeRoom.Participants {
		if p.Identity == claims.UserID && p.ExUserID != "" {
			exUserID = p.ExUserID
			break
		}
	}
	if exUserID == claims.UserID && req.Inviter != nil && strings.TrimSpace(req.Inviter.ExUserID) != "" {
		exUserID = strings.TrimSpace(req.Inviter.ExUserID)
	}

	if h.cfg.OA.InviteMode == "jby_push" {
		h.handleInviteJBYPush(w, r, claims.RoomID, roomTitle, claims.UserID, claims.Name, hookURL, roomJGBH, toInvite, alreadyInRoom)
		return
	}

	payload := oa.InviteHookPayload{
		RoomID:      claims.RoomID,
		RoomSID:     activeRoom.RoomInfo.SID,
		OAMeetingID: oaMeetingID,
		RoomTitle:   roomTitle,
		Inviter: oa.InviterInfo{
			UserID:   claims.UserID,
			ExUserID: exUserID,
			Name:     claims.Name,
		},
		Invitees:  toInvite,
		InvitedAt: h.now().UTC().Unix(),
	}

	if err := h.oa.SendInviteHook(r.Context(), hookURL, payload); err != nil {
		log.Printf("[invite] room_id=%s inviter=%s hook=%s failed: %v", claims.RoomID, claims.UserID, hookURL, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "发送 OA 邀请通知失败"})
		return
	}

	invitedIDs := make([]string, 0, len(toInvite))
	for _, u := range toInvite {
		invitedIDs = append(invitedIDs, u.UserID)
	}

	log.Printf("[invite] ok room_id=%s inviter=%s hook=%q invitees=%d already_in_room=%d",
		claims.RoomID, claims.UserID, hookURL, len(invitedIDs), len(alreadyInRoom))

	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    fmt.Sprintf("已成功发送 %d 条参会邀请", len(invitedIDs)),
		"data": map[string]any{
			"invited":         invitedIDs,
			"already_in_room": alreadyInRoom,
		},
	})
}

// handleInviteJBYPush mints an individual join token per invitee and pushes a
// direct join-link reminder via pushRemindsByUserid.service.
func (h *ClientHandler) handleInviteJBYPush(
	w http.ResponseWriter,
	r *http.Request,
	roomID, roomTitle, inviterID, inviterName, pushURL, roomJGBH string,
	toInvite []oa.InviteeInfo,
	alreadyInRoom []string,
) {
	displayTitle := strings.TrimSpace(roomTitle)
	if displayTitle == "" {
		if strings.TrimSpace(inviterName) != "" {
			displayTitle = inviterName + "的视频会议"
		} else {
			displayTitle = "视频会议"
		}
	}

	sendZXBM := strings.TrimSpace(roomJGBH)
	zxbmSource := "dynamic"
	if sendZXBM == "" {
		sendZXBM = h.cfg.OA.JBYPush.SendZXBM
		zxbmSource = "default"
	}

	cachedAvatars := map[string]string{}
	if cache, ok := h.store.(avatarCacheStore); ok && len(toInvite) > 0 {
		ids := make([]string, 0, len(toInvite))
		for _, u := range toInvite {
			if strings.TrimSpace(u.Avatar) == "" && strings.TrimSpace(u.UserID) != "" {
				ids = append(ids, strings.TrimSpace(u.UserID))
			}
		}
		if len(ids) > 0 {
			if got, err := cache.GetUserAvatars(r.Context(), h.avatarScope(roomJGBH), ids); err == nil {
				cachedAvatars = got
			}
		}
	}

	invitedIDs := make([]string, 0, len(toInvite))
	failedIDs := make([]string, 0)
	for _, u := range toInvite {
		profilePic := strings.TrimSpace(u.Avatar)
		if profilePic == "" {
			profilePic = strings.TrimSpace(cachedAvatars[u.UserID])
		}
		token, err := h.pnm.GetJoinToken(r.Context(), pnm.GetJoinTokenReq{
			RoomID: roomID,
			UserInfo: pnm.UserInfo{
				Name:    u.Name,
				UserID:  u.UserID,
				IsAdmin: false,
				UserMetadata: &pnm.UserMetadata{
					ExUserID:   u.UserID,
					ProfilePic: profilePic,
				},
			},
		})
		if err != nil {
			log.Printf("[invite-jby] room_id=%s inviter=%s invitee=%s getJoinToken failed: %v", roomID, inviterID, u.UserID, err)
			failedIDs = append(failedIDs, u.UserID)
			continue
		}

		joinURL := fmt.Sprintf("/?access_token=%s", url.QueryEscape(token))
		if h.cfg.PlugNmeet.PublicBaseURL != "" {
			joinURL = h.cfg.PlugNmeet.PublicBaseURL + joinURL
		}

		content := fmt.Sprintf("[%s]邀请您参加：%s，邀请有效时间10分钟，过期请联系邀请人重新下发链接。", displayTitle, joinURL)
		respText, err := h.oa.SendJBYPushRemind(r.Context(), pushURL, oa.JBYPushRemindPayload{
			SendContent: content,
			SendTo:      h.cfg.OA.JBYPush.SendTo,
			SendTitle:   h.cfg.OA.JBYPush.SendTitle,
			SendType:    h.cfg.OA.JBYPush.SendType,
			SendUsers:   u.UserID,
			SendZXBM:    sendZXBM,
		})
		if err != nil {
			log.Printf("[invite-jby] fail room_id=%s inviter=%s invitee=%s push_url=%q send_zxbm=%s(%s) err=%v",
				roomID, inviterID, u.UserID, pushURL, sendZXBM, zxbmSource, err)
			failedIDs = append(failedIDs, u.UserID)
			continue
		}
		if len(respText) > 512 {
			respText = respText[:512] + "...(truncated)"
		}
		log.Printf("[invite-jby] ok room_id=%s inviter=%s invitee=%s push_url=%q send_zxbm=%s(%s) resp=%s",
			roomID, inviterID, u.UserID, pushURL, sendZXBM, zxbmSource, respText)
		invitedIDs = append(invitedIDs, u.UserID)
	}

	if len(invitedIDs) == 0 {
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"status": false,
			"msg":    "发送 OA 邀请通知失败",
			"data": map[string]any{
				"invited":         invitedIDs,
				"failed":          failedIDs,
				"already_in_room": alreadyInRoom,
			},
		})
		return
	}

	msg := fmt.Sprintf("已成功发送 %d 条参会邀请", len(invitedIDs))
	if len(failedIDs) > 0 {
		msg = fmt.Sprintf("已发送 %d 条参会邀请，%d 条发送失败", len(invitedIDs), len(failedIDs))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    msg,
		"data": map[string]any{
			"invited":         invitedIDs,
			"failed":          failedIDs,
			"already_in_room": alreadyInRoom,
		},
	})
}

type AvatarLookupUser struct {
	UserID   string `json:"user_id"`
	ExUserID string `json:"ex_user_id,omitempty"`
	Name     string `json:"name"`
}

type AvatarLookupReq struct {
	Users []AvatarLookupUser `json:"users"`
}

func (h *ClientHandler) avatarScope(roomJGBH string) string {
	scope := strings.TrimSpace(roomJGBH)
	if scope == "" && h.cfg.OA.OrgMode == "jby" {
		scope = strings.TrimSpace(h.cfg.OA.JBY.JGBH)
	}
	if scope == "" {
		return "default"
	}
	return scope
}

func (h *ClientHandler) cacheOrgUserAvatars(ctx context.Context, scope string, users []oa.OrgUser) {
	cache, ok := h.store.(avatarCacheStore)
	if !ok || len(users) == 0 {
		return
	}
	toSet := make(map[string]string, len(users))
	for _, u := range users {
		uid := strings.TrimSpace(u.UserID)
		avatar := strings.TrimSpace(u.Avatar)
		if uid != "" && avatar != "" {
			toSet[uid] = avatar
		}
	}
	if len(toSet) > 0 {
		_ = cache.SetUserAvatars(ctx, scope, toSet, avatarCacheTTL)
	}
}

func isGuestOrSystemUserID(uid string) bool {
	lower := strings.ToLower(strings.TrimSpace(uid))
	return lower == "" ||
		strings.HasPrefix(lower, "guest-") ||
		strings.HasPrefix(lower, "guest_") ||
		strings.HasPrefix(lower, "recorder") ||
		strings.HasPrefix(lower, "pnm_")
}

// HandleOrgAvatars resolves OA avatars in batch for in-room participants whose
// join token did not include profile_pic. Results are cached in Redis (24h hit / 15m miss)
// so large meetings do not amplify queries against OA.
func (h *ClientHandler) HandleOrgAvatars(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	claims, err := h.verifyClientJWT(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	activeRoom, err := h.pnm.GetActiveRoomInfo(r.Context(), claims.RoomID)
	if err != nil {
		if errors.Is(err, pnm.ErrRoomNotActive) {
			writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "会议未在进行中"})
			return
		}
		log.Printf("[avatars] room_id=%s getActiveRoomInfo failed: %v", claims.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验会议状态失败"})
		return
	}
	if !activeRoom.HasUser(claims.UserID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "当前用户不在会议中"})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 512<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "failed to read request body"})
		return
	}
	var req AvatarLookupReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "invalid JSON body"})
		return
	}

	type targetUser struct {
		userID   string
		lookupID string
		name     string
	}
	targets := make([]targetUser, 0, len(req.Users))
	seen := make(map[string]struct{}, len(req.Users))
	for _, u := range req.Users {
		if len(targets) >= maxAvatarLookupUsers {
			break
		}
		uid := strings.TrimSpace(u.UserID)
		exID := strings.TrimSpace(u.ExUserID)
		name := strings.TrimSpace(u.Name)
		if uid == "" || isGuestOrSystemUserID(uid) {
			continue
		}
		if !activeRoom.HasUser(uid) && (exID == "" || !activeRoom.HasUser(exID)) {
			continue
		}
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}
		lookupID := exID
		if lookupID == "" || isGuestOrSystemUserID(lookupID) {
			lookupID = uid
		}
		targets = append(targets, targetUser{
			userID:   uid,
			lookupID: lookupID,
			name:     name,
		})
	}

	if len(targets) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{
			"status":  true,
			"msg":     "success",
			"avatars": map[string]string{},
		})
		return
	}

	roomJGBH := ""
	roomPTURL := ""
	if roomMeta, mErr := h.store.GetRoom(r.Context(), claims.RoomID); mErr == nil && roomMeta != nil {
		roomJGBH = strings.TrimSpace(roomMeta.JGBH)
		roomPTURL = strings.TrimSpace(roomMeta.PTURL)
	}
	scope := h.avatarScope(roomJGBH)

	avatars := make(map[string]string, len(targets))
	misses := make([]targetUser, 0)

	cache, hasCache := h.store.(avatarCacheStore)
	if hasCache {
		lookupKeys := make([]string, 0, len(targets)*2)
		keySeen := make(map[string]struct{}, len(targets)*2)
		addKey := func(k string) {
			if k == "" {
				return
			}
			if _, ok := keySeen[k]; !ok {
				keySeen[k] = struct{}{}
				lookupKeys = append(lookupKeys, k)
			}
		}
		for _, t := range targets {
			addKey(t.userID)
			addKey(t.lookupID)
		}
		if cached, cErr := cache.GetUserAvatars(r.Context(), scope, lookupKeys); cErr == nil {
			for _, t := range targets {
				val, ok := cached[t.lookupID]
				if !ok && t.userID != t.lookupID {
					val, ok = cached[t.userID]
				}
				if ok {
					if val != "" {
						avatars[t.userID] = val
					}
					continue
				}
				if t.name != "" {
					misses = append(misses, t)
				}
			}
		} else {
			for _, t := range targets {
				if t.name != "" {
					misses = append(misses, t)
				}
			}
		}
	} else {
		for _, t := range targets {
			if t.name != "" {
				misses = append(misses, t)
			}
		}
	}

	if len(misses) > 0 {
		byName := make(map[string][]targetUser)
		names := make([]string, 0)
		for _, t := range misses {
			if _, ok := byName[t.name]; !ok {
				names = append(names, t.name)
			}
			byName[t.name] = append(byName[t.name], t)
		}

		lookupCtx, cancel := context.WithTimeout(r.Context(), avatarLookupTimeout)
		defer cancel()

		var (
			mu       sync.Mutex
			hits     = make(map[string]string)
			negCache = make(map[string]string)
			sem      = make(chan struct{}, avatarLookupMaxConc)
			wg       sync.WaitGroup
		)

		for _, name := range names {
			group := byName[name]
			wg.Add(1)
			go func(kw string, users []targetUser) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
				case <-lookupCtx.Done():
					return
				}
				defer func() { <-sem }()

				orgRes, qErr := h.queryOrgAvatarsSingleflight(lookupCtx, scope, oa.OrgQueryParams{
					OperatorUserID: claims.UserID,
					Keyword:        kw,
					JGBH:           roomJGBH,
					PTURL:          roomPTURL,
				})
				if qErr != nil {
					log.Printf("[avatars] room_id=%s keyword=%q query OA failed: %v", claims.RoomID, kw, qErr)
					return
				}

				foundByID := make(map[string]string, len(orgRes.Users))
				mu.Lock()
				for _, ou := range orgRes.Users {
					oid := strings.TrimSpace(ou.UserID)
					av := strings.TrimSpace(ou.Avatar)
					if oid != "" && av != "" {
						foundByID[oid] = av
						hits[oid] = av
					}
				}
				for _, tu := range users {
					av := foundByID[tu.lookupID]
					if av == "" && tu.userID != tu.lookupID {
						av = foundByID[tu.userID]
					}
					if av != "" {
						avatars[tu.userID] = av
						hits[tu.userID] = av
						hits[tu.lookupID] = av
					} else {
						negCache[tu.lookupID] = ""
						if tu.userID != tu.lookupID {
							negCache[tu.userID] = ""
						}
					}
				}
				mu.Unlock()
			}(name, group)
		}
		wg.Wait()

		if hasCache {
			if len(hits) > 0 {
				_ = cache.SetUserAvatars(r.Context(), scope, hits, avatarCacheTTL)
			}
			if len(negCache) > 0 {
				// Avoid overwriting a positive hit discovered in another goroutine.
				for k := range hits {
					delete(negCache, k)
				}
				if len(negCache) > 0 {
					_ = cache.SetUserAvatars(r.Context(), scope, negCache, avatarNegativeTTL)
				}
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status":  true,
		"msg":     "success",
		"avatars": avatars,
	})
}

// queryOrgAvatarsSingleflight coalesces concurrent cold-cache OA lookups for the
// same (scope, pt_url, keyword) across simultaneous client requests.
func (h *ClientHandler) queryOrgAvatarsSingleflight(
	ctx context.Context,
	scope string,
	params oa.OrgQueryParams,
) (*oa.OrgQueryResult, error) {
	key := scope + "\x00" + strings.TrimSpace(params.PTURL) + "\x00" + params.Keyword

	h.avatarFlightMu.Lock()
	if h.avatarFlight == nil {
		h.avatarFlight = make(map[string]*avatarInflightCall)
	}
	if call, ok := h.avatarFlight[key]; ok {
		h.avatarFlightMu.Unlock()
		select {
		case <-call.done:
			return call.res, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &avatarInflightCall{done: make(chan struct{})}
	h.avatarFlight[key] = call
	h.avatarFlightMu.Unlock()

	go func() {
		reqCtx, cancel := context.WithTimeout(context.Background(), avatarLookupTimeout)
		defer cancel()
		call.res, call.err = h.oa.QueryOrg(reqCtx, params)
		h.avatarFlightMu.Lock()
		delete(h.avatarFlight, key)
		h.avatarFlightMu.Unlock()
		close(call.done)
	}()

	select {
	case <-call.done:
		return call.res, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// HandleHostLeft marks the host's current meeting as voluntarily left so that
// the host can immediately start a new meeting without being rejoined into or
// blocked by the old room while other participants stay in it.
func (h *ClientHandler) HandleHostLeft(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	claims, err := h.verifyClientJWT(r)
	if err != nil {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	meta, err := h.store.GetRoom(r.Context(), claims.RoomID)
	if err != nil {
		log.Printf("[host-left] room_id=%s user_id=%s read redis failed: %v", claims.RoomID, claims.UserID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "读取会议信息失败"})
		return
	}

	isCreator := meta != nil && strings.TrimSpace(meta.CreatedBy) == claims.UserID
	if !claims.IsAdmin && !isCreator {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "仅主持人可标记主动离开会议"})
		return
	}

	var updated store.RoomHookMeta
	if meta != nil {
		updated = *meta
	} else {
		if _, rErr := h.pnm.GetActiveRoomInfo(r.Context(), claims.RoomID); rErr != nil {
			if errors.Is(rErr, pnm.ErrRoomNotActive) {
				writeJSON(w, http.StatusOK, map[string]any{"status": true, "msg": "ok"})
				return
			}
			log.Printf("[host-left] room_id=%s user_id=%s check active room failed: %v", claims.RoomID, claims.UserID, rErr)
			writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验会议状态失败"})
			return
		}
		updated = store.RoomHookMeta{
			RoomID:    claims.RoomID,
			CreatedAt: h.now().UTC().Unix(),
		}
	}
	leftUsers := make(map[string]int64, len(updated.VoluntarilyLeftUsers)+1)
	for uid, ts := range updated.VoluntarilyLeftUsers {
		leftUsers[uid] = ts
	}
	leftUsers[claims.UserID] = h.now().UTC().Unix()
	updated.VoluntarilyLeftUsers = leftUsers

	if err := h.store.SaveRoom(r.Context(), updated); err != nil {
		log.Printf("[host-left] room_id=%s user_id=%s save redis failed: %v", claims.RoomID, claims.UserID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "保存离开状态失败"})
		return
	}

	log.Printf("[host-left] ok room_id=%s user_id=%s", claims.RoomID, claims.UserID)
	writeJSON(w, http.StatusOK, map[string]any{"status": true, "msg": "ok"})
}
