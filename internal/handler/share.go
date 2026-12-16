package handler

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"plugnmeet-oa-ext/internal/pnm"
	"plugnmeet-oa-ext/internal/store"
)

const (
	shareCodeAlphabet   = "23456789abcdefghjkmnpqrstuvwxyz"
	shareCodeLength     = 8
	maxGuestNameRunes   = 32
	publicInfoRateLimit = 30
	publicJoinRateLimit = 20
	rateLimitWindow     = time.Minute
)

// ipRateLimiter provides lightweight per-IP fixed-window rate limiting for public endpoints.
type ipRateLimiter struct {
	mu      sync.Mutex
	buckets map[string]*rateBucket
}

type rateBucket struct {
	count   int
	resetAt time.Time
}

func newIPRateLimiter() *ipRateLimiter {
	return &ipRateLimiter{buckets: make(map[string]*rateBucket)}
}

func (l *ipRateLimiter) allow(ip string, limit int, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Periodic lightweight cleanup to keep memory bounded.
	if len(l.buckets) > 2048 {
		for k, b := range l.buckets {
			if now.After(b.resetAt) {
				delete(l.buckets, k)
			}
		}
	}

	b, ok := l.buckets[ip]
	if !ok || now.After(b.resetAt) {
		l.buckets[ip] = &rateBucket{count: 1, resetAt: now.Add(rateLimitWindow)}
		return true
	}
	if b.count >= limit {
		return false
	}
	b.count++
	return true
}

func extractClientIP(r *http.Request) string {
	// Prefer X-Real-IP written by trusted reverse proxy (Nginx sets $remote_addr),
	// avoiding client-spoofed leading entries in X-Forwarded-For.
	if xri := strings.TrimSpace(r.Header.Get("X-Real-IP")); xri != "" {
		return xri
	}
	if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
		parts := strings.Split(xff, ",")
		for i := len(parts) - 1; i >= 0; i-- {
			if ip := strings.TrimSpace(parts[i]); ip != "" {
				return ip
			}
		}
	}
	host, _, err := net.SplitHostPort(strings.TrimSpace(r.RemoteAddr))
	if err == nil && host != "" {
		return host
	}
	return strings.TrimSpace(r.RemoteAddr)
}

func generateShareCode() (string, error) {
	buf := make([]byte, shareCodeLength)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	out := make([]byte, shareCodeLength)
	n := byte(len(shareCodeAlphabet))
	for i, b := range buf {
		out[i] = shareCodeAlphabet[b%n]
	}
	return string(out), nil
}

func generateGuestUserID() (string, error) {
	buf := make([]byte, 5)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "guest_" + hex.EncodeToString(buf), nil
}

func constantTimeEqual(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// HandleShareInfo issues or retrieves the room's share_code and guest join link
// for any authenticated participant currently in the active meeting.
func (h *ClientHandler) HandleShareInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost && r.Method != http.MethodGet {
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
		log.Printf("[share-info] room_id=%s getActiveRoomInfo failed: %v", claims.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验会议状态失败"})
		return
	}
	if !activeRoom.HasUser(claims.UserID) {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "当前用户不在会议中"})
		return
	}

	// Serialize read-generate-save for share_code and bind it to activeRoom.RoomInfo.SID
	// so recreating a room with the same room_id invalidates previous session share links.
	activeSID := strings.TrimSpace(activeRoom.RoomInfo.SID)

	h.shareMu.Lock()
	meta, err := h.store.GetRoom(r.Context(), claims.RoomID)
	if err != nil {
		h.shareMu.Unlock()
		log.Printf("[share-info] room_id=%s read redis failed: %v", claims.RoomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "读取会议分享信息失败"})
		return
	}

	if meta == nil {
		meta = &store.RoomHookMeta{
			RoomID:    claims.RoomID,
			RoomSID:   activeSID,
			RoomTitle: strings.TrimSpace(activeRoom.RoomInfo.RoomTitle),
			CreatedBy: claims.UserID,
			CreatedAt: h.now().Unix(),
		}
	}

	shareCode := strings.TrimSpace(meta.ShareCode)
	sidMismatch := activeSID != "" && strings.TrimSpace(meta.RoomSID) != activeSID
	if shareCode == "" || sidMismatch {
		code, gErr := generateShareCode()
		if gErr != nil {
			h.shareMu.Unlock()
			log.Printf("[share-info] room_id=%s generate share code failed: %v", claims.RoomID, gErr)
			writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "生成分享码失败"})
			return
		}
		meta.ShareCode = code
		meta.RoomSID = activeSID
		if meta.RoomTitle == "" || sidMismatch {
			meta.RoomTitle = strings.TrimSpace(activeRoom.RoomInfo.RoomTitle)
		}
		if sErr := h.store.SaveRoom(r.Context(), *meta); sErr != nil {
			h.shareMu.Unlock()
			log.Printf("[share-info] room_id=%s save share code failed: %v", claims.RoomID, sErr)
			writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "保存会议分享信息失败"})
			return
		}
		shareCode = code
	}
	h.shareMu.Unlock()

	roomTitle := strings.TrimSpace(activeRoom.RoomInfo.RoomTitle)
	if roomTitle == "" {
		roomTitle = strings.TrimSpace(meta.RoomTitle)
	}
	if roomTitle == "" {
		roomTitle = "视频会议"
	}

	sharePath := fmt.Sprintf("/assets/join.html?room_id=%s&code=%s",
		url.QueryEscape(claims.RoomID),
		url.QueryEscape(shareCode),
	)
	shareURL := sharePath
	if h.cfg.PlugNmeet.PublicBaseURL != "" {
		shareURL = h.cfg.PlugNmeet.PublicBaseURL + sharePath
	}

	log.Printf("[share-info] ok room_id=%s user_id=%s", claims.RoomID, claims.UserID)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"room_id":    claims.RoomID,
			"room_title": roomTitle,
			"share_code": shareCode,
			"share_path": sharePath,
			"share_url":  shareURL,
		},
	})
}

// HandlePublicMeetingInfo validates (room_id, code) and returns basic meeting title
// for the guest join page without requiring authentication.
func (h *ClientHandler) HandlePublicMeetingInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	ip := extractClientIP(r)
	if h.infoLimiter != nil && !h.infoLimiter.allow(ip, publicInfoRateLimit, h.now()) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"status": false, "msg": "请求过于频繁，请稍后再试"})
		return
	}

	roomID := strings.TrimSpace(r.URL.Query().Get("room_id"))
	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if roomID == "" || code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "邀请链接缺少必要参数"})
		return
	}

	meta, err := h.store.GetRoom(r.Context(), roomID)
	if err != nil {
		log.Printf("[public-info] room_id=%s read redis failed: %v", roomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验邀请链接失败"})
		return
	}
	if meta == nil || !constantTimeEqual(strings.TrimSpace(meta.ShareCode), code) {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "邀请链接无效或已过期"})
		return
	}

	activeRoom, err := h.pnm.GetActiveRoomInfo(r.Context(), roomID)
	if err != nil {
		if errors.Is(err, pnm.ErrRoomNotActive) {
			writeJSON(w, http.StatusGone, map[string]any{"status": false, "msg": "会议已结束或未开始"})
			return
		}
		log.Printf("[public-info] room_id=%s getActiveRoomInfo failed: %v", roomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "查询会议状态失败"})
		return
	}
	if activeSID := strings.TrimSpace(activeRoom.RoomInfo.SID); activeSID != "" &&
		strings.TrimSpace(meta.RoomSID) != "" &&
		strings.TrimSpace(meta.RoomSID) != activeSID {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "邀请链接无效或已过期"})
		return
	}

	roomTitle := strings.TrimSpace(activeRoom.RoomInfo.RoomTitle)
	if roomTitle == "" {
		roomTitle = strings.TrimSpace(meta.RoomTitle)
	}
	if roomTitle == "" {
		roomTitle = "视频会议"
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"room_id":    roomID,
			"room_title": roomTitle,
		},
	})
}

type publicJoinReq struct {
	RoomID     string          `json:"room_id"`
	Code       string          `json:"code"`
	Name       string          `json:"name"`
	ClientType json.RawMessage `json:"client_type,omitempty"`
}

// HandlePublicMeetingJoin validates (room_id, code, name) and issues a non-admin
// guest access_token so recipients of a shared link can join directly.
func (h *ClientHandler) HandlePublicMeetingJoin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"status": false, "msg": "method not allowed"})
		return
	}

	ip := extractClientIP(r)
	if h.joinLimiter != nil && !h.joinLimiter.allow(ip, publicJoinRateLimit, h.now()) {
		writeJSON(w, http.StatusTooManyRequests, map[string]any{"status": false, "msg": "请求过于频繁，请稍后再试"})
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 16*1024))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "读取请求体失败"})
		return
	}
	var req publicJoinReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请求体 JSON 格式错误"})
		return
	}

	roomID := strings.TrimSpace(req.RoomID)
	code := strings.TrimSpace(req.Code)
	name := strings.TrimSpace(req.Name)
	if roomID == "" || code == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "邀请链接无效或缺少参数"})
		return
	}
	nameRunes := utf8.RuneCountInString(name)
	if nameRunes == 0 || nameRunes > maxGuestNameRunes {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": "请输入 1-32 位有效姓名"})
		return
	}

	meta, err := h.store.GetRoom(r.Context(), roomID)
	if err != nil {
		log.Printf("[public-join] room_id=%s read redis failed: %v", roomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验邀请链接失败"})
		return
	}
	if meta == nil || !constantTimeEqual(strings.TrimSpace(meta.ShareCode), code) {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "邀请链接无效或已过期"})
		return
	}

	activeRoom, err := h.pnm.GetActiveRoomInfo(r.Context(), roomID)
	if err != nil {
		if errors.Is(err, pnm.ErrRoomNotActive) {
			writeJSON(w, http.StatusGone, map[string]any{"status": false, "msg": "会议已结束或未开始"})
			return
		}
		log.Printf("[public-join] room_id=%s getActiveRoomInfo failed: %v", roomID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "校验会议状态失败"})
		return
	}
	if activeSID := strings.TrimSpace(activeRoom.RoomInfo.SID); activeSID != "" &&
		strings.TrimSpace(meta.RoomSID) != "" &&
		strings.TrimSpace(meta.RoomSID) != activeSID {
		writeJSON(w, http.StatusForbidden, map[string]any{"status": false, "msg": "邀请链接无效或已过期"})
		return
	}

	guestUserID, err := generateGuestUserID()
	if err != nil {
		log.Printf("[public-join] room_id=%s generate guest id failed: %v", roomID, err)
		writeJSON(w, http.StatusInternalServerError, map[string]any{"status": false, "msg": "生成参会身份失败"})
		return
	}

	clientType, err := parseClientType(req.ClientType)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"status": false, "msg": err.Error()})
		return
	}

	token, err := h.pnm.GetJoinToken(r.Context(), pnm.GetJoinTokenReq{
		RoomID: roomID,
		UserInfo: pnm.UserInfo{
			Name:       name,
			UserID:     guestUserID,
			IsAdmin:    false,
			ClientType: clientType,
			UserMetadata: &pnm.UserMetadata{
				ExUserID: guestUserID,
			},
		},
	})
	if err != nil {
		log.Printf("[public-join] room_id=%s guest=%s getJoinToken failed: %v", roomID, guestUserID, err)
		writeJSON(w, http.StatusBadGateway, map[string]any{"status": false, "msg": "签发入会凭证失败"})
		return
	}

	roomTitle := strings.TrimSpace(activeRoom.RoomInfo.RoomTitle)
	if roomTitle == "" {
		roomTitle = strings.TrimSpace(meta.RoomTitle)
	}
	if roomTitle == "" {
		roomTitle = "视频会议"
	}

	joinPath := fmt.Sprintf("/?access_token=%s", url.QueryEscape(token))
	joinURL := joinPath
	if h.cfg.PlugNmeet.PublicBaseURL != "" {
		joinURL = h.cfg.PlugNmeet.PublicBaseURL + joinPath
	}
	log.Printf("[public-join] ok room_id=%s guest_id=%s name=%q client_type=%d ip=%s", roomID, guestUserID, name, clientType, ip)
	writeJSON(w, http.StatusOK, map[string]any{
		"status": true,
		"msg":    "success",
		"data": map[string]any{
			"room_id":      roomID,
			"room_title":   roomTitle,
			"access_token": token,
			"join_path":    joinPath,
			"join_url":     joinURL,
		},
	})
}
