package pnm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"plugnmeet-oa-ext/internal/auth"
)

var ErrRoomNotActive = errors.New("room is not active")

type Client interface {
	CreateRoom(ctx context.Context, req CreateRoomReq) (*RoomInfo, error)
	GetJoinToken(ctx context.Context, req GetJoinTokenReq) (string, error)
	GetActiveRoomInfo(ctx context.Context, roomID string) (*ActiveRoomInfo, error)
	GetActiveRoomsInfo(ctx context.Context) ([]*ActiveRoomInfo, error)
}

type HTTPClient struct {
	baseURL    string
	apiKey     string
	secret     string
	httpClient *http.Client
}

func NewHTTPClient(baseURL, apiKey, secret string, timeout time.Duration) *HTTPClient {
	return &HTTPClient{
		baseURL: baseURL,
		apiKey:  apiKey,
		secret:  secret,
		httpClient: &http.Client{
			Timeout: timeout,
		},
	}
}

type CreateRoomReq struct {
	RoomID          string       `json:"room_id"`
	EmptyTimeout    uint32       `json:"empty_timeout,omitempty"`
	MaxParticipants uint32       `json:"max_participants,omitempty"`
	Metadata        RoomMetadata `json:"metadata"`
}

type RoomMetadata struct {
	RoomTitle           string               `json:"room_title"`
	WelcomeMessage      string               `json:"welcome_message,omitempty"`
	WebhookURL          string               `json:"webhook_url,omitempty"`
	LogoutURL           string               `json:"logout_url,omitempty"`
	RoomFeatures        RoomCreateFeatures   `json:"room_features"`
	DefaultLockSettings *DefaultLockSettings `json:"default_lock_settings,omitempty"`
	ExtraData           map[string]string    `json:"extra_data,omitempty"`
}

type RoomCreateFeatures struct {
	AllowWebcams        bool                 `json:"allow_webcams"`
	MuteOnStart         bool                 `json:"mute_on_start"`
	AllowScreenShare    bool                 `json:"allow_screen_share"`
	AdminOnlyWebcams    bool                 `json:"admin_only_webcams"`
	RoomDuration        uint64               `json:"room_duration,omitempty"`
	EnableAnalytics     bool                 `json:"enable_analytics"`
	WaitingRoomFeatures *WaitingRoomFeatures `json:"waiting_room_features,omitempty"`
	RecordingFeatures   *RecordingFeatures   `json:"recording_features,omitempty"`
}

type WaitingRoomFeatures struct {
	IsActive bool `json:"is_active"`
}

type RecordingFeatures struct {
	IsAllow                  bool `json:"is_allow"`
	IsAllowCloud             bool `json:"is_allow_cloud"`
	IsAllowLocal             bool `json:"is_allow_local"`
	EnableAutoCloudRecording bool `json:"enable_auto_cloud_recording"`
}

type DefaultLockSettings struct {
	LockMicrophone    *bool `json:"lock_microphone,omitempty"`
	LockWebcam        *bool `json:"lock_webcam,omitempty"`
	LockScreenSharing *bool `json:"lock_screen_sharing,omitempty"`
	LockWhiteboard    *bool `json:"lock_whiteboard,omitempty"`
	LockSharedNotepad *bool `json:"lock_shared_notepad,omitempty"`
}

type RoomInfo struct {
	RoomID    string `json:"room_id"`
	SID       string `json:"sid"`
	RoomTitle string `json:"room_title"`
}

type createRoomAPIRes struct {
	Status     bool      `json:"status"`
	Msg        string    `json:"msg"`
	StatusCode string    `json:"status_code"`
	RoomInfo   *RoomInfo `json:"room_info"`
}

type GetJoinTokenReq struct {
	RoomID   string   `json:"room_id"`
	UserInfo UserInfo `json:"user_info"`
}

type UserInfo struct {
	Name         string        `json:"name"`
	UserID       string        `json:"user_id"`
	IsAdmin      bool          `json:"is_admin"`
	UserMetadata *UserMetadata `json:"user_metadata,omitempty"`
}

type UserMetadata struct {
	ExUserID   string `json:"ex_user_id,omitempty"`
	ProfilePic string `json:"profile_pic,omitempty"`
}

type getJoinTokenAPIRes struct {
	Status     bool   `json:"status"`
	Msg        string `json:"msg"`
	StatusCode string `json:"status_code"`
	Token      string `json:"token"`
}

type ActiveRoomInfo struct {
	RoomInfo     RoomInfo
	Participants []ActiveParticipant
}

type ActiveParticipant struct {
	Identity string
	ExUserID string
	Name     string
	IsAdmin  bool
}

func (a *ActiveRoomInfo) HasUser(id string) bool {
	if a == nil || id == "" {
		return false
	}
	for _, p := range a.Participants {
		if p.Identity == id || (p.ExUserID != "" && p.ExUserID == id) {
			return true
		}
	}
	return false
}

func (a *ActiveRoomInfo) HasAdminUser(id string) bool {
	if a == nil || id == "" {
		return false
	}
	for _, p := range a.Participants {
		if !p.IsAdmin {
			continue
		}
		if p.Identity == id || (p.ExUserID != "" && p.ExUserID == id) {
			return true
		}
	}
	return false
}

type activeRoomPayload struct {
	RoomInfo         RoomInfo `json:"room_info"`
	ParticipantsInfo []struct {
		Identity string `json:"identity"`
		Name     string `json:"name"`
		Metadata string `json:"metadata"`
	} `json:"participants_info"`
}

type getActiveRoomInfoAPIRes struct {
	Status     bool               `json:"status"`
	Msg        string             `json:"msg"`
	StatusCode string             `json:"status_code"`
	Room       *activeRoomPayload `json:"room"`
}

type getActiveRoomsInfoAPIRes struct {
	Status     bool                 `json:"status"`
	Msg        string               `json:"msg"`
	StatusCode string               `json:"status_code"`
	Rooms      []*activeRoomPayload `json:"rooms"`
}

func convertActiveRoomPayload(raw *activeRoomPayload) *ActiveRoomInfo {
	if raw == nil {
		return nil
	}
	info := &ActiveRoomInfo{
		RoomInfo:     raw.RoomInfo,
		Participants: make([]ActiveParticipant, 0, len(raw.ParticipantsInfo)),
	}
	for _, p := range raw.ParticipantsInfo {
		ap := ActiveParticipant{
			Identity: p.Identity,
			Name:     p.Name,
		}
		if p.Metadata != "" {
			var meta struct {
				ExUserID string `json:"ex_user_id"`
				IsAdmin  bool   `json:"is_admin"`
			}
			if err := json.Unmarshal([]byte(p.Metadata), &meta); err == nil {
				ap.ExUserID = meta.ExUserID
				ap.IsAdmin = meta.IsAdmin
			}
		}
		info.Participants = append(info.Participants, ap)
	}
	return info
}

func (c *HTTPClient) CreateRoom(ctx context.Context, req CreateRoomReq) (*RoomInfo, error) {
	var res createRoomAPIRes
	if err := c.doAuthPost(ctx, "/auth/room/create", req, &res); err != nil {
		return nil, err
	}
	if !res.Status || res.RoomInfo == nil {
		return nil, fmt.Errorf("plugnmeet create room failed (%s): %s", res.StatusCode, res.Msg)
	}
	return res.RoomInfo, nil
}

func (c *HTTPClient) GetJoinToken(ctx context.Context, req GetJoinTokenReq) (string, error) {
	var res getJoinTokenAPIRes
	if err := c.doAuthPost(ctx, "/auth/room/getJoinToken", req, &res); err != nil {
		return "", err
	}
	if !res.Status || res.Token == "" {
		return "", fmt.Errorf("plugnmeet getJoinToken failed (%s): %s", res.StatusCode, res.Msg)
	}
	return res.Token, nil
}

func (c *HTTPClient) GetActiveRoomInfo(ctx context.Context, roomID string) (*ActiveRoomInfo, error) {
	var res getActiveRoomInfoAPIRes
	if err := c.doAuthPost(ctx, "/auth/room/getActiveRoomInfo", map[string]string{"room_id": roomID}, &res); err != nil {
		return nil, err
	}
	if !res.Status || res.Room == nil {
		if res.StatusCode == "ROOM_NOT_FOUND" || res.StatusCode == "ROOM_NOT_ACTIVE" {
			return nil, ErrRoomNotActive
		}
		return nil, fmt.Errorf("plugnmeet getActiveRoomInfo failed (%s): %s", res.StatusCode, res.Msg)
	}

	return convertActiveRoomPayload(res.Room), nil
}

func (c *HTTPClient) GetActiveRoomsInfo(ctx context.Context) ([]*ActiveRoomInfo, error) {
	var res getActiveRoomsInfoAPIRes
	if err := c.doAuthPost(ctx, "/auth/room/getActiveRoomsInfo", map[string]any{}, &res); err != nil {
		return nil, err
	}
	if !res.Status {
		// plugNMeet returns status=false, status_code="NOT_FOUND" when no room is active.
		if res.StatusCode == "NOT_FOUND" || res.StatusCode == "ROOM_NOT_FOUND" {
			return []*ActiveRoomInfo{}, nil
		}
		return nil, fmt.Errorf("plugnmeet getActiveRoomsInfo failed (%s): %s", res.StatusCode, res.Msg)
	}
	out := make([]*ActiveRoomInfo, 0, len(res.Rooms))
	for _, raw := range res.Rooms {
		if info := convertActiveRoomPayload(raw); info != nil {
			out = append(out, info)
		}
	}
	return out, nil
}

func (c *HTTPClient) doAuthPost(ctx context.Context, path string, payload any, out any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal request %s: %w", path, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request %s: %w", path, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("API-KEY", c.apiKey)
	req.Header.Set("HASH-SIGNATURE", auth.SignHMAC(c.secret, body))

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call plugnmeet %s: %w", path, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("read plugnmeet %s response: %w", path, err)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("plugnmeet %s HTTP %d: %s", path, resp.StatusCode, string(respBody))
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("decode plugnmeet %s response: %w", path, err)
	}
	return nil
}
