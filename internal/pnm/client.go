package pnm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"plugnmeet-oa-ext/internal/auth"
)

var ErrRoomNotActive = errors.New("room is not active")

// FlexInt64 decodes both JSON numbers (123) and protojson int64 strings ("123").
type FlexInt64 int64

func (f *FlexInt64) UnmarshalJSON(b []byte) error {
	s := strings.TrimSpace(string(b))
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		s = s[1 : len(s)-1]
	}
	if s == "" {
		*f = 0
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return err
	}
	*f = FlexInt64(v)
	return nil
}

type Client interface {
	CreateRoom(ctx context.Context, req CreateRoomReq) (*RoomInfo, error)
	GetJoinToken(ctx context.Context, req GetJoinTokenReq) (string, error)
	GetActiveRoomInfo(ctx context.Context, roomID string) (*ActiveRoomInfo, error)
	GetActiveRoomsInfo(ctx context.Context) ([]*ActiveRoomInfo, error)
	EndRoom(ctx context.Context, roomID string) error
	BroadcastToRoom(ctx context.Context, req BroadcastToRoomReq) error
	FetchPastRooms(ctx context.Context, req FetchPastRoomsReq) (*FetchPastRoomsResult, error)
	FetchRecordings(ctx context.Context, req FetchRecordingsReq) (*FetchRecordingsResult, error)
	GetRecordingDownloadToken(ctx context.Context, recordID string) (string, error)
	DeleteRecording(ctx context.Context, recordID string) error
	GetArtifactDownloadToken(ctx context.Context, artifactID string) (string, error)
	DownloadArtifact(ctx context.Context, token string) ([]byte, error)
}

// IsInternalUser reports whether userID belongs to a built-in PlugNmeet bot/agent
// that should be excluded from human participant counts.
func IsInternalUser(userID string) bool {
	if userID == "" {
		return false
	}
	if userID == "RECORDER_BOT" || userID == "RTMP_BOT" {
		return true
	}
	for _, prefix := range []string{"ingres_", "pnm_agent-", "pnm_tts_agent-"} {
		if strings.HasPrefix(userID, prefix) {
			return true
		}
	}
	return false
}

type AnalyticsResult struct {
	Room  *AnalyticsRoomInfo  `json:"room"`
	Users []AnalyticsUserInfo `json:"users"`
}

type AnalyticsRoomInfo struct {
	RoomID         string    `json:"room_id"`
	RoomTitle      string    `json:"room_title"`
	RoomTotalUsers FlexInt64 `json:"room_total_users"`
	RoomCreation   FlexInt64 `json:"room_creation"`
	RoomEnded      FlexInt64 `json:"room_ended"`
	RoomDuration   FlexInt64 `json:"room_duration"`
}

type AnalyticsUserInfo struct {
	UserID   string               `json:"user_id"`
	Name     string               `json:"name"`
	IsAdmin  bool                 `json:"is_admin"`
	ExUserID string               `json:"ex_user_id,omitempty"`
	Events   []AnalyticsEventData `json:"events,omitempty"`
}

type AnalyticsEventData struct {
	Name   string                `json:"name"`
	Total  uint32                `json:"total"`
	Values []AnalyticsEventValue `json:"values,omitempty"`
}

type AnalyticsEventValue struct {
	Time  FlexInt64 `json:"time"`
	Value string    `json:"value"`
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
	RoomID             string    `json:"room_id"`
	SID                string    `json:"sid"`
	RoomTitle          string    `json:"room_title"`
	JoinedParticipants FlexInt64 `json:"joined_participants,omitempty"`
	IsRecording        int32     `json:"is_recording,omitempty"`
	IsActiveRTMP       int32     `json:"is_active_rtmp,omitempty"`
	IsBreakoutRoom     int32     `json:"is_breakout_room,omitempty"`
	CreationTime       FlexInt64 `json:"creation_time,omitempty"`
}

type BroadcastToRoomReq struct {
	RoomID          string                          `json:"room_id"`
	OnlyToAdmins    bool                            `json:"only_to_admins,omitempty"`
	ToUserID        string                          `json:"to_user_id,omitempty"`
	ChatMsg         *BroadcastToRoomChatMessage     `json:"chat_msg,omitempty"`
	NotificationMsg *BroadcastToRoomNotificationMsg `json:"notification_msg,omitempty"`
}

type BroadcastToRoomChatMessage struct {
	Message string `json:"message"`
}

type BroadcastToRoomNotificationMsg struct {
	Text      string `json:"text"`
	Type      string `json:"type,omitempty"`
	WithSound bool   `json:"with_sound,omitempty"`
}

type FetchPastRoomsReq struct {
	RoomIDs []string `json:"room_ids,omitempty"`
	From    uint32   `json:"from,omitempty"`
	Limit   uint32   `json:"limit,omitempty"`
	OrderBy string   `json:"order_by,omitempty"`
}

type PastRoomInfo struct {
	RoomTitle          string    `json:"room_title"`
	RoomID             string    `json:"room_id"`
	RoomSID            string    `json:"room_sid"`
	JoinedParticipants FlexInt64 `json:"joined_participants"`
	WebhookURL         string    `json:"webhook_url,omitempty"`
	Created            string    `json:"created"`
	Ended              string    `json:"ended"`
	AnalyticsFileID    string    `json:"analytics_file_id,omitempty"`
}

type FetchPastRoomsResult struct {
	TotalRooms FlexInt64      `json:"total_rooms"`
	From       uint32         `json:"from"`
	Limit      uint32         `json:"limit"`
	OrderBy    string         `json:"order_by"`
	RoomsList  []PastRoomInfo `json:"rooms_list"`
}

type FetchRecordingsReq struct {
	RoomIDs []string `json:"room_ids,omitempty"`
	RoomSID string   `json:"room_sid,omitempty"`
	From    uint32   `json:"from,omitempty"`
	Limit   uint32   `json:"limit,omitempty"`
	OrderBy string   `json:"order_by,omitempty"`
}

type RecordingMetadata struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
}

type RecordingInfo struct {
	RecordID         string             `json:"record_id"`
	RoomID           string             `json:"room_id"`
	RoomSID          string             `json:"room_sid"`
	FilePath         string             `json:"file_path"`
	FileSize         float64            `json:"file_size"`
	CreationTime     FlexInt64          `json:"creation_time"`
	RoomCreationTime FlexInt64          `json:"room_creation_time"`
	Metadata         *RecordingMetadata `json:"metadata,omitempty"`
}

type FetchRecordingsResult struct {
	TotalRecordings FlexInt64       `json:"total_recordings"`
	From            uint32          `json:"from"`
	Limit           uint32          `json:"limit"`
	OrderBy         string          `json:"order_by"`
	RecordingsList  []RecordingInfo `json:"recordings_list"`
}

type commonAPIRes struct {
	Status     bool   `json:"status"`
	Msg        string `json:"msg"`
	StatusCode string `json:"status_code"`
}

type fetchPastRoomsAPIRes struct {
	Status     bool                  `json:"status"`
	Msg        string                `json:"msg"`
	StatusCode string                `json:"status_code"`
	Result     *FetchPastRoomsResult `json:"result"`
}

type fetchRecordingsAPIRes struct {
	Status     bool                   `json:"status"`
	Msg        string                 `json:"msg"`
	StatusCode string                 `json:"status_code"`
	Result     *FetchRecordingsResult `json:"result"`
}

type getDownloadTokenAPIRes struct {
	Status     bool   `json:"status"`
	Msg        string `json:"msg"`
	StatusCode string `json:"status_code"`
	Token      string `json:"token"`
}

type createRoomAPIRes struct {
	Status     bool      `json:"status"`
	Msg        string    `json:"msg"`
	StatusCode string    `json:"status_code"`
	RoomInfo   *RoomInfo `json:"room_info"`
}

const (
	ClientTypeWeb       int32 = 0
	ClientTypeHybridWeb int32 = 1
)

type GetJoinTokenReq struct {
	RoomID   string   `json:"room_id"`
	UserInfo UserInfo `json:"user_info"`
}

type UserInfo struct {
	Name         string        `json:"name"`
	UserID       string        `json:"user_id"`
	IsAdmin      bool          `json:"is_admin"`
	ClientType   int32         `json:"client_type,omitempty"`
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

func (c *HTTPClient) EndRoom(ctx context.Context, roomID string) error {
	var res commonAPIRes
	if err := c.doAuthPost(ctx, "/auth/room/endRoom", map[string]string{"room_id": roomID}, &res); err != nil {
		return err
	}
	if !res.Status {
		return fmt.Errorf("plugnmeet endRoom failed (%s): %s", res.StatusCode, res.Msg)
	}
	return nil
}

func (c *HTTPClient) BroadcastToRoom(ctx context.Context, req BroadcastToRoomReq) error {
	var res commonAPIRes
	if err := c.doAuthPost(ctx, "/auth/room/broadcastToRoom", req, &res); err != nil {
		return err
	}
	if !res.Status {
		return fmt.Errorf("plugnmeet broadcastToRoom failed (%s): %s", res.StatusCode, res.Msg)
	}
	return nil
}

func (c *HTTPClient) FetchPastRooms(ctx context.Context, req FetchPastRoomsReq) (*FetchPastRoomsResult, error) {
	if req.Limit == 0 {
		req.Limit = 20
	}
	if req.OrderBy == "" {
		req.OrderBy = "DESC"
	}
	var res fetchPastRoomsAPIRes
	if err := c.doAuthPost(ctx, "/auth/room/fetchPastRooms", req, &res); err != nil {
		return nil, err
	}
	if !res.Status || res.Result == nil {
		if res.StatusCode == "NOT_FOUND" || res.StatusCode == "ROOM_NOT_FOUND" {
			return &FetchPastRoomsResult{
				From:      req.From,
				Limit:     req.Limit,
				OrderBy:   req.OrderBy,
				RoomsList: []PastRoomInfo{},
			}, nil
		}
		return nil, fmt.Errorf("plugnmeet fetchPastRooms failed (%s): %s", res.StatusCode, res.Msg)
	}
	if res.Result.RoomsList == nil {
		res.Result.RoomsList = []PastRoomInfo{}
	}
	return res.Result, nil
}

func (c *HTTPClient) FetchRecordings(ctx context.Context, req FetchRecordingsReq) (*FetchRecordingsResult, error) {
	if req.Limit == 0 {
		req.Limit = 20
	}
	if req.OrderBy == "" {
		req.OrderBy = "DESC"
	}
	var res fetchRecordingsAPIRes
	if err := c.doAuthPost(ctx, "/auth/recording/fetch", req, &res); err != nil {
		return nil, err
	}
	if !res.Status || res.Result == nil {
		if res.StatusCode == "NOT_FOUND" {
			return &FetchRecordingsResult{
				From:           req.From,
				Limit:          req.Limit,
				OrderBy:        req.OrderBy,
				RecordingsList: []RecordingInfo{},
			}, nil
		}
		return nil, fmt.Errorf("plugnmeet fetchRecordings failed (%s): %s", res.StatusCode, res.Msg)
	}
	if res.Result.RecordingsList == nil {
		res.Result.RecordingsList = []RecordingInfo{}
	}
	return res.Result, nil
}

func (c *HTTPClient) GetRecordingDownloadToken(ctx context.Context, recordID string) (string, error) {
	var res getDownloadTokenAPIRes
	if err := c.doAuthPost(ctx, "/auth/recording/getDownloadToken", map[string]string{"record_id": recordID}, &res); err != nil {
		return "", err
	}
	if !res.Status || res.Token == "" {
		return "", fmt.Errorf("plugnmeet getDownloadToken failed (%s): %s", res.StatusCode, res.Msg)
	}
	return res.Token, nil
}

func (c *HTTPClient) DeleteRecording(ctx context.Context, recordID string) error {
	var res commonAPIRes
	if err := c.doAuthPost(ctx, "/auth/recording/delete", map[string]string{"record_id": recordID}, &res); err != nil {
		return err
	}
	if !res.Status {
		return fmt.Errorf("plugnmeet deleteRecording failed (%s): %s", res.StatusCode, res.Msg)
	}
	return nil
}

func (c *HTTPClient) GetArtifactDownloadToken(ctx context.Context, artifactID string) (string, error) {
	var res getDownloadTokenAPIRes
	if err := c.doAuthPost(ctx, "/auth/artifact/getDownloadToken", map[string]string{"artifact_id": artifactID}, &res); err != nil {
		return "", err
	}
	if !res.Status || res.Token == "" {
		return "", fmt.Errorf("plugnmeet getArtifactDownloadToken failed (%s): %s", res.StatusCode, res.Msg)
	}
	return res.Token, nil
}

func (c *HTTPClient) DownloadArtifact(ctx context.Context, token string) ([]byte, error) {
	u := strings.TrimRight(c.baseURL, "/") + "/download/artifact/" + url.PathEscape(token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, fmt.Errorf("build download artifact request: %w", err)
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download artifact: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read artifact body: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("download artifact HTTP %d: %s", resp.StatusCode, string(body))
	}
	return body, nil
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
