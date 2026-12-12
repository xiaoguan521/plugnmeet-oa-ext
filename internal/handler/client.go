package handler

import (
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

const maxInviteesPerRequest = 200

type ClientHandler struct {
	cfg         *config.Config
	pnm         pnm.Client
	oa          oa.Client
	store       store.RoomStore
	now         func() time.Time
	infoLimiter *ipRateLimiter
	joinLimiter *ipRateLimiter
	shareMu     sync.Mutex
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

	invitedIDs := make([]string, 0, len(toInvite))
	failedIDs := make([]string, 0)
	for _, u := range toInvite {
		token, err := h.pnm.GetJoinToken(r.Context(), pnm.GetJoinTokenReq{
			RoomID: roomID,
			UserInfo: pnm.UserInfo{
				Name:    u.Name,
				UserID:  u.UserID,
				IsAdmin: false,
				UserMetadata: &pnm.UserMetadata{
					ExUserID: u.UserID,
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
