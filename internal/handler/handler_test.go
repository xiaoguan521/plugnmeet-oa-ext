package handler

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"plugnmeet-oa-ext/internal/auth"
	"plugnmeet-oa-ext/internal/config"
	"plugnmeet-oa-ext/internal/oa"
	"plugnmeet-oa-ext/internal/pnm"
	"plugnmeet-oa-ext/internal/store"
)

type memStore struct {
	mu      sync.Mutex
	rooms   map[string]store.RoomHookMeta
	avatars map[string]string
}

func (m *memStore) SaveRoom(_ context.Context, meta store.RoomHookMeta) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rooms == nil {
		m.rooms = map[string]store.RoomHookMeta{}
	}
	m.rooms[meta.RoomID] = meta
	return nil
}

func (m *memStore) GetRoom(_ context.Context, roomID string) (*store.RoomHookMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.rooms[roomID]
	if !ok {
		return nil, nil
	}
	return &v, nil
}

func (m *memStore) GetUserAvatars(_ context.Context, scope string, userIDs []string) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	res := make(map[string]string)
	for _, uid := range userIDs {
		if v, ok := m.avatars[scope+":"+uid]; ok {
			res[uid] = v
		}
	}
	return res, nil
}

func (m *memStore) SetUserAvatars(_ context.Context, scope string, avatars map[string]string, _ time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.avatars == nil {
		m.avatars = make(map[string]string)
	}
	for uid, av := range avatars {
		m.avatars[scope+":"+uid] = av
	}
	return nil
}

type fakePNM struct {
	lastCreateReq  pnm.CreateRoomReq
	createCalled   int
	tokenReqs      []pnm.GetJoinTokenReq
	activeRoom     *pnm.ActiveRoomInfo
	activeRooms    []*pnm.ActiveRoomInfo
	endedRoomIDs   []string
	broadcasts     []pnm.BroadcastToRoomReq
	pastRoomsRes   *pnm.FetchPastRoomsResult
	recordingsRes  *pnm.FetchRecordingsResult
	deletedRecIDs   []string
	deleteRecErr    map[string]error
	downloadTokens  map[string]string
	artifactFiles   map[string][]byte
	artifactCalls   int
	artifactCallsMu sync.Mutex
}

func (f *fakePNM) CreateRoom(_ context.Context, req pnm.CreateRoomReq) (*pnm.RoomInfo, error) {
	f.createCalled++
	f.lastCreateReq = req
	return &pnm.RoomInfo{
		RoomID:    req.RoomID,
		SID:       "sid-001",
		RoomTitle: req.Metadata.RoomTitle,
	}, nil
}

func (f *fakePNM) GetJoinToken(_ context.Context, req pnm.GetJoinTokenReq) (string, error) {
	f.tokenReqs = append(f.tokenReqs, req)
	return "tok-" + req.UserInfo.UserID, nil
}

func (f *fakePNM) GetActiveRoomInfo(_ context.Context, _ string) (*pnm.ActiveRoomInfo, error) {
	if f.activeRoom == nil {
		return nil, pnm.ErrRoomNotActive
	}
	return f.activeRoom, nil
}

func (f *fakePNM) GetActiveRoomsInfo(_ context.Context) ([]*pnm.ActiveRoomInfo, error) {
	if f.activeRooms != nil {
		return f.activeRooms, nil
	}
	if f.activeRoom != nil {
		return []*pnm.ActiveRoomInfo{f.activeRoom}, nil
	}
	return []*pnm.ActiveRoomInfo{}, nil
}

func (f *fakePNM) EndRoom(_ context.Context, roomID string) error {
	f.endedRoomIDs = append(f.endedRoomIDs, roomID)
	return nil
}

func (f *fakePNM) BroadcastToRoom(_ context.Context, req pnm.BroadcastToRoomReq) error {
	f.broadcasts = append(f.broadcasts, req)
	return nil
}

func (f *fakePNM) FetchPastRooms(_ context.Context, req pnm.FetchPastRoomsReq) (*pnm.FetchPastRoomsResult, error) {
	if f.pastRoomsRes != nil {
		return f.pastRoomsRes, nil
	}
	return &pnm.FetchPastRoomsResult{From: req.From, Limit: req.Limit, RoomsList: []pnm.PastRoomInfo{}}, nil
}

func (f *fakePNM) FetchRecordings(_ context.Context, req pnm.FetchRecordingsReq) (*pnm.FetchRecordingsResult, error) {
	if f.recordingsRes != nil {
		return f.recordingsRes, nil
	}
	return &pnm.FetchRecordingsResult{From: req.From, Limit: req.Limit, RecordingsList: []pnm.RecordingInfo{}}, nil
}

func (f *fakePNM) GetRecordingDownloadToken(_ context.Context, recordID string) (string, error) {
	if f.downloadTokens != nil {
		if tok, ok := f.downloadTokens[recordID]; ok {
			return tok, nil
		}
	}
	return "dl-tok-" + recordID, nil
}

func (f *fakePNM) DeleteRecording(_ context.Context, recordID string) error {
	if f.deleteRecErr != nil {
		if err := f.deleteRecErr[recordID]; err != nil {
			return err
		}
	}
	f.deletedRecIDs = append(f.deletedRecIDs, recordID)
	return nil
}

func (f *fakePNM) GetArtifactDownloadToken(_ context.Context, artifactID string) (string, error) {
	f.artifactCallsMu.Lock()
	f.artifactCalls++
	f.artifactCallsMu.Unlock()
	if f.artifactFiles != nil {
		if _, ok := f.artifactFiles[artifactID]; ok {
			return "art-tok-" + artifactID, nil
		}
	}
	return "", errors.New("artifact not found")
}

func (f *fakePNM) DownloadArtifact(_ context.Context, token string) ([]byte, error) {
	aid := strings.TrimPrefix(token, "art-tok-")
	if f.artifactFiles != nil {
		if b, ok := f.artifactFiles[aid]; ok {
			return b, nil
		}
	}
	return nil, errors.New("artifact file missing")
}

type fakeOA struct {
	mu            sync.Mutex
	orgResult     *oa.OrgQueryResult
	orgQueryFn    func(params oa.OrgQueryParams) (*oa.OrgQueryResult, error)
	orgCalls      int
	lastOrgParams oa.OrgQueryParams
	lastHookURL   string
	lastPayload   oa.InviteHookPayload
	inviteCalled  int
	pushURLs      []string
	pushPayloads  []oa.JBYPushRemindPayload
}

func (f *fakeOA) QueryOrg(_ context.Context, params oa.OrgQueryParams) (*oa.OrgQueryResult, error) {
	f.mu.Lock()
	f.orgCalls++
	f.lastOrgParams = params
	fn := f.orgQueryFn
	res := f.orgResult
	f.mu.Unlock()
	if fn != nil {
		return fn(params)
	}
	if res == nil {
		return &oa.OrgQueryResult{Departments: []oa.Department{}, Users: []oa.OrgUser{}}, nil
	}
	return res, nil
}

func (f *fakeOA) SendInviteHook(_ context.Context, hookURL string, payload oa.InviteHookPayload) error {
	f.inviteCalled++
	f.lastHookURL = hookURL
	f.lastPayload = payload
	return nil
}

func (f *fakeOA) SendJBYPushRemind(_ context.Context, pushURL string, payload oa.JBYPushRemindPayload) (string, error) {
	f.pushURLs = append(f.pushURLs, pushURL)
	f.pushPayloads = append(f.pushPayloads, payload)
	return `{"success":true,"totalcount":1}`, nil
}

func testConfig() *config.Config {
	return &config.Config{
		PlugNmeet: config.PlugNmeetConfig{
			InternalURL:   "http://plugnmeet-server:8080",
			PublicBaseURL: "https://meet.example.com",
			APIKey:        "plugnmeet",
			Secret:        "test-secret",
		},
		OA: config.OAConfig{
			DefaultInviteHookURL: "https://oa.internal/api/pnm/invite",
			AllowedHookHosts:     []string{"oa.internal"},
		},
	}
}

func signTestJWT(secret, apiKey, roomID, userID, name string, isAdmin bool, now time.Time) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	payloadBytes, _ := json.Marshal(map[string]any{
		"iss":      apiKey,
		"sub":      userID,
		"nbf":      now.Add(-time.Minute).Unix(),
		"exp":      now.Add(10 * time.Minute).Unix(),
		"room_id":  roomID,
		"user_id":  userID,
		"name":     name,
		"is_admin": isAdmin,
	})
	payload := base64.RawURLEncoding.EncodeToString(payloadBytes)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(hdr + "." + payload))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return hdr + "." + payload + "." + sig
}

func TestCreateMeeting_SuccessAndSSRFReject(t *testing.T) {
	cfg := testConfig()
	st := &memStore{}
	fp := &fakePNM{}
	h := NewMeetingHandler(cfg, fp, st)

	body := []byte(`{
		"room_id": "oa-mtg-100",
		"oa_meeting_id": "OA_88",
		"room_title": "部门例会",
		"webhook_url": "https://oa.internal/api/pnm/events",
		"invite_hook_url": "https://oa.internal/api/pnm/custom-invite",
		"host": {"user_id": "emp_1", "name": "张三"}
	}`)

	req := httptest.NewRequest(http.MethodPost, "/ext/oa/meeting/create", bytes.NewReader(body))
	req.Header.Set("API-KEY", cfg.PlugNmeet.APIKey)
	req.Header.Set("HASH-SIGNATURE", auth.SignHMAC(cfg.PlugNmeet.Secret, body))
	rec := httptest.NewRecorder()
	h.HandleCreateMeeting(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if fp.lastCreateReq.Metadata.RoomFeatures.WaitingRoomFeatures == nil ||
		fp.lastCreateReq.Metadata.RoomFeatures.WaitingRoomFeatures.IsActive {
		t.Fatal("expected waiting room explicitly disabled")
	}
	saved, _ := st.GetRoom(context.Background(), "oa-mtg-100")
	if saved == nil || saved.InviteHookURL != "https://oa.internal/api/pnm/custom-invite" {
		t.Fatalf("unexpected saved hook meta: %+v", saved)
	}

	// SSRF host not in allowlist must be rejected with 400.
	badBody := []byte(`{
		"room_id": "oa-mtg-101",
		"room_title": "非法回调",
		"invite_hook_url": "http://169.254.169.254/latest/meta-data",
		"host": {"user_id": "emp_1", "name": "张三"}
	}`)
	badReq := httptest.NewRequest(http.MethodPost, "/ext/oa/meeting/create", bytes.NewReader(badBody))
	badReq.Header.Set("API-KEY", cfg.PlugNmeet.APIKey)
	badReq.Header.Set("HASH-SIGNATURE", auth.SignHMAC(cfg.PlugNmeet.Secret, badBody))
	badRec := httptest.NewRecorder()
	h.HandleCreateMeeting(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for disallowed hook host, got %d", badRec.Code)
	}
}

func TestClientOrgAndInvite_NonAdminAllowedAndFiltersInRoom(t *testing.T) {
	cfg := testConfig()
	now := time.Unix(1765422000, 0).UTC()
	st := &memStore{}
	_ = st.SaveRoom(context.Background(), store.RoomHookMeta{
		RoomID:        "oa-mtg-100",
		OAMeetingID:   "OA_88",
		RoomTitle:     "部门例会",
		InviteHookURL: "https://oa.internal/api/pnm/custom-invite",
	})

	fp := &fakePNM{
		activeRoom: &pnm.ActiveRoomInfo{
			RoomInfo: pnm.RoomInfo{RoomID: "oa-mtg-100", SID: "sid-001", RoomTitle: "部门例会"},
			Participants: []pnm.ActiveParticipant{
				{Identity: "emp_1", ExUserID: "emp_1", Name: "张三"},
				{Identity: "emp_2", ExUserID: "emp_2", Name: "李四"},
			},
		},
	}
	fo := &fakeOA{
		orgResult: &oa.OrgQueryResult{
			Departments: []oa.Department{{DeptID: "d1", Name: "研发部"}},
			Users: []oa.OrgUser{
				{UserID: "emp_2", Name: "李四", Department: "研发部"},
				{UserID: "emp_3", Name: "王五", Department: "研发部"},
			},
		},
	}

	ch := NewClientHandler(cfg, fp, fo, st)
	ch.now = func() time.Time { return now }

	// Non-admin participant (emp_2) should be allowed to query org and invite others.
	jwtTok := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "oa-mtg-100", "emp_2", "李四", false, now)

	// 1. Org tree
	orgReq := httptest.NewRequest(http.MethodGet, "/ext/client/org/tree?keyword=王", nil)
	orgReq.Header.Set("Authorization", "Bearer "+jwtTok)
	orgRec := httptest.NewRecorder()
	ch.HandleOrgTree(orgRec, orgReq)
	if orgRec.Code != http.StatusOK {
		t.Fatalf("org expected 200, got %d: %s", orgRec.Code, orgRec.Body.String())
	}
	var orgResp struct {
		Status bool         `json:"status"`
		Users  []oa.OrgUser `json:"users"`
	}
	if err := json.Unmarshal(orgRec.Body.Bytes(), &orgResp); err != nil {
		t.Fatalf("unmarshal org resp: %v", err)
	}
	if len(orgResp.Users) != 2 || !orgResp.Users[0].InRoom || orgResp.Users[1].InRoom {
		t.Fatalf("unexpected in_room flags: %+v", orgResp.Users)
	}

	// 2. Invite (emp_1 is already in room, emp_3 is not)
	invBody := []byte(`{
		"invitees": [
			{"user_id": "emp_1", "name": "张三"},
			{"user_id": "emp_3", "name": "王五", "department": "研发部"}
		]
	}`)
	invReq := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/invite", bytes.NewReader(invBody))
	invReq.Header.Set("Authorization", "Bearer "+jwtTok)
	invRec := httptest.NewRecorder()
	ch.HandleInvite(invRec, invReq)
	if invRec.Code != http.StatusOK {
		t.Fatalf("invite expected 200, got %d: %s", invRec.Code, invRec.Body.String())
	}
	if fo.inviteCalled != 1 {
		t.Fatalf("expected OA hook called once, got %d", fo.inviteCalled)
	}
	if fo.lastHookURL != "https://oa.internal/api/pnm/custom-invite" {
		t.Fatalf("unexpected hook url: %s", fo.lastHookURL)
	}
	if len(fo.lastPayload.Invitees) != 1 || fo.lastPayload.Invitees[0].UserID != "emp_3" {
		t.Fatalf("expected only emp_3 invited, got: %+v", fo.lastPayload.Invitees)
	}
	if fo.lastPayload.Inviter.UserID != "emp_2" || fo.lastPayload.OAMeetingID != "OA_88" {
		t.Fatalf("unexpected inviter/meta: %+v", fo.lastPayload)
	}
}

func TestClientInvite_JBYPushMintsTokenPerUser(t *testing.T) {
	cfg := testConfig()
	cfg.OA.InviteMode = "jby_push"
	cfg.OA.JBYPush = config.JBYPushConfig{
		SendTo:    "zmd,app_02",
		SendTitle: "视频会议",
		SendType:  "txt",
		SendZXBM:  "1000000001",
	}

	now := time.Unix(1765422000, 0).UTC()
	st := &memStore{}
	_ = st.SaveRoom(context.Background(), store.RoomHookMeta{
		RoomID:        "oa-mtg-200",
		RoomTitle:     "张三的视频会议",
		InviteHookURL: "http://oa.internal/PT/business/messages/pushRemindsByUserid.service",
	})

	fp := &fakePNM{
		activeRoom: &pnm.ActiveRoomInfo{
			RoomInfo: pnm.RoomInfo{RoomID: "oa-mtg-200", SID: "sid-200", RoomTitle: "张三的视频会议"},
			Participants: []pnm.ActiveParticipant{
				{Identity: "200000001", ExUserID: "200000001", Name: "张三"},
			},
		},
	}
	fo := &fakeOA{}

	ch := NewClientHandler(cfg, fp, fo, st)
	ch.now = func() time.Time { return now }

	jwtTok := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "oa-mtg-200", "200000001", "张三", true, now)
	invBody := []byte(`{
		"invitees": [
			{"user_id": "200000001", "name": "张三"},
			{"user_id": "200000002", "name": "李四"},
			{"user_id": "200000003", "name": "王五"}
		]
	}`)
	req := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/invite", bytes.NewReader(invBody))
	req.Header.Set("Authorization", "Bearer "+jwtTok)
	rec := httptest.NewRecorder()
	ch.HandleInvite(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(fp.tokenReqs) != 2 {
		t.Fatalf("expected 2 join tokens minted (excluding in-room user), got %d", len(fp.tokenReqs))
	}
	if fp.tokenReqs[0].UserInfo.IsAdmin || fp.tokenReqs[1].UserInfo.IsAdmin {
		t.Fatal("invitee join tokens must not be admin")
	}
	if len(fo.pushPayloads) != 2 {
		t.Fatalf("expected 2 push calls, got %d", len(fo.pushPayloads))
	}
	if fo.pushPayloads[0].SendUsers != "200000002" || fo.pushPayloads[1].SendUsers != "200000003" {
		t.Fatalf("unexpected sendUsers: %+v", fo.pushPayloads)
	}
	if fo.pushPayloads[0].SendTo != "zmd,app_02" || fo.pushPayloads[0].SendZXBM != "1000000001" {
		t.Fatalf("unexpected push metadata: %+v", fo.pushPayloads[0])
	}
	wantSub := "https://meet.example.com/?access_token=tok-200000002"
	if !bytes.Contains([]byte(fo.pushPayloads[0].SendContent), []byte(wantSub)) {
		t.Fatalf("expected sendContent to contain %q, got %q", wantSub, fo.pushPayloads[0].SendContent)
	}
}

func TestDynamicJGBHFromInviteHookURL_EndToEnd(t *testing.T) {
	cfg := testConfig()
	cfg.OA.InviteMode = "jby_push"
	cfg.OA.JBYPush = config.JBYPushConfig{
		SendTo:    "zmd,app_02",
		SendTitle: "视频会议",
		SendType:  "txt",
		SendZXBM:  "1000000001",
	}

	now := time.Unix(1765422000, 0).UTC()
	st := &memStore{}
	fp := &fakePNM{
		activeRoom: &pnm.ActiveRoomInfo{
			RoomInfo: pnm.RoomInfo{RoomID: "oa-mtg-dyn", SID: "sid-dyn", RoomTitle: "动态机构测试会"},
			Participants: []pnm.ActiveParticipant{
				{Identity: "200000001", ExUserID: "200000001", Name: "张三"},
			},
		},
	}
	fo := &fakeOA{}

	// 1. Create meeting with ?jgbh=9900000001&pt_url=oa.internal%3A3203 on invite_hook_url
	mh := NewMeetingHandler(cfg, fp, st)
	mh.now = func() time.Time { return now }
	createBody := []byte(`{
		"room_id": "oa-mtg-dyn",
		"room_title": "动态机构测试会",
		"invite_hook_url": "http://oa.internal/PT/business/messages/pushRemindsByUserid.service?jgbh=9900000001&pt_url=oa.internal%3A3203",
		"host": {"user_id": "200000001", "name": "张三"}
	}`)
	cReq := httptest.NewRequest(http.MethodPost, "/ext/oa/meeting/create", bytes.NewReader(createBody))
	cReq.Header.Set("API-KEY", cfg.PlugNmeet.APIKey)
	cReq.Header.Set("HASH-SIGNATURE", auth.SignHMAC(cfg.PlugNmeet.Secret, createBody))
	cRec := httptest.NewRecorder()
	mh.HandleCreateMeeting(cRec, cReq)
	if cRec.Code != http.StatusOK {
		t.Fatalf("create expected 200, got %d: %s", cRec.Code, cRec.Body.String())
	}

	saved, _ := st.GetRoom(context.Background(), "oa-mtg-dyn")
	if saved == nil || saved.JGBH != "9900000001" || saved.PTURL != "http://oa.internal:3203" ||
		saved.InviteHookURL != "http://oa.internal/PT/business/messages/pushRemindsByUserid.service" {
		t.Fatalf("expected stripped url, jgbh and pt_url stored, got: %+v", saved)
	}

	// 2. Query org -> must pass dynamic jgbh=9900000001 and pt_url=http://oa.internal:3203
	ch := NewClientHandler(cfg, fp, fo, st)
	ch.now = func() time.Time { return now }
	jwtTok := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "oa-mtg-dyn", "200000001", "张三", true, now)

	orgReq := httptest.NewRequest(http.MethodGet, "/ext/client/org/tree?keyword=李", nil)
	orgReq.Header.Set("Authorization", "Bearer "+jwtTok)
	orgRec := httptest.NewRecorder()
	ch.HandleOrgTree(orgRec, orgReq)
	if orgRec.Code != http.StatusOK {
		t.Fatalf("org expected 200, got %d: %s", orgRec.Code, orgRec.Body.String())
	}
	if fo.lastOrgParams.JGBH != "9900000001" || fo.lastOrgParams.PTURL != "http://oa.internal:3203" {
		t.Fatalf("expected dynamic jgbh & pt_url passed to QueryOrg, got %+v", fo.lastOrgParams)
	}

	// 3. Invite -> must push to stripped URL with sendZxbm=9900000001
	invBody := []byte(`{"invitees":[{"user_id":"200000002","name":"李四"}]}`)
	invReq := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/invite", bytes.NewReader(invBody))
	invReq.Header.Set("Authorization", "Bearer "+jwtTok)
	invRec := httptest.NewRecorder()
	ch.HandleInvite(invRec, invReq)
	if invRec.Code != http.StatusOK {
		t.Fatalf("invite expected 200, got %d: %s", invRec.Code, invRec.Body.String())
	}
	if len(fo.pushURLs) != 1 || fo.pushURLs[0] != "http://oa.internal/PT/business/messages/pushRemindsByUserid.service" {
		t.Fatalf("unexpected pushURLs: %+v", fo.pushURLs)
	}
	if fo.pushPayloads[0].SendZXBM != "9900000001" {
		t.Fatalf("expected sendZxbm=9900000001, got %q", fo.pushPayloads[0].SendZXBM)
	}

	// 4. Idempotent repeat create without invite_hook_url must preserve existing dynamic values
	repeatBody := []byte(`{
		"room_id": "oa-mtg-dyn",
		"room_title": "动态机构测试会",
		"host": {"user_id": "200000001", "name": "张三"}
	}`)
	rReq := httptest.NewRequest(http.MethodPost, "/ext/oa/meeting/create", bytes.NewReader(repeatBody))
	rReq.Header.Set("API-KEY", cfg.PlugNmeet.APIKey)
	rReq.Header.Set("HASH-SIGNATURE", auth.SignHMAC(cfg.PlugNmeet.Secret, repeatBody))
	rRec := httptest.NewRecorder()
	mh.HandleCreateMeeting(rRec, rReq)
	if rRec.Code != http.StatusOK {
		t.Fatalf("repeat create expected 200, got %d: %s", rRec.Code, rRec.Body.String())
	}
	afterRepeat, _ := st.GetRoom(context.Background(), "oa-mtg-dyn")
	if afterRepeat == nil || afterRepeat.JGBH != "9900000001" || afterRepeat.PTURL != "http://oa.internal:3203" ||
		afterRepeat.InviteHookURL != "http://oa.internal/PT/business/messages/pushRemindsByUserid.service" {
		t.Fatalf("repeat create overwrote existing dynamic hook metadata: %+v", afterRepeat)
	}
}

func TestCreateMeeting_SingleActiveRoomPerHost(t *testing.T) {
	cfg := testConfig()
	cfg.Meeting.HostConflictAction = "block"
	st := &memStore{}
	_ = st.SaveRoom(context.Background(), store.RoomHookMeta{
		RoomID:      "oa-mtg-old",
		OAMeetingID: "OA_OLD",
		RoomTitle:   "正在进行的周会",
		CreatedBy:   "emp_1",
	})

	fp := &fakePNM{
		activeRooms: []*pnm.ActiveRoomInfo{
			{
				RoomInfo: pnm.RoomInfo{RoomID: "oa-mtg-old", SID: "sid-old", RoomTitle: "正在进行的周会"},
				Participants: []pnm.ActiveParticipant{
					{Identity: "emp_1", ExUserID: "emp_1", Name: "张三", IsAdmin: true},
					{Identity: "emp_2", ExUserID: "emp_2", Name: "李四", IsAdmin: false},
				},
			},
		},
	}

	mh := NewMeetingHandler(cfg, fp, st)
	sendCreate := func(bodyStr string) *httptest.ResponseRecorder {
		b := []byte(bodyStr)
		req := httptest.NewRequest(http.MethodPost, "/ext/oa/meeting/create", bytes.NewReader(b))
		req.Header.Set("API-KEY", cfg.PlugNmeet.APIKey)
		req.Header.Set("HASH-SIGNATURE", auth.SignHMAC(cfg.PlugNmeet.Secret, b))
		rec := httptest.NewRecorder()
		mh.HandleCreateMeeting(rec, req)
		return rec
	}

	// 1. Same host trying to create a different room -> blocked with HTTP 200 + HOST_HAS_ACTIVE_MEETING
	rec := sendCreate(`{"room_id":"oa-mtg-new","room_title":"新会","host":{"user_id":"emp_1","name":"张三"}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200 business error, got %d: %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Status bool   `json:"status"`
		Code   string `json:"code"`
		Msg    string `json:"msg"`
		Data   struct {
			RoomID      string `json:"room_id"`
			SID         string `json:"sid"`
			RoomTitle   string `json:"room_title"`
			OAMeetingID string `json:"oa_meeting_id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal conflict resp: %v", err)
	}
	if resp.Status || resp.Code != "HOST_HAS_ACTIVE_MEETING" || resp.Data.RoomID != "oa-mtg-old" || resp.Data.OAMeetingID != "OA_OLD" {
		t.Fatalf("unexpected conflict resp: %+v", resp)
	}
	if fp.createCalled != 0 || len(fp.tokenReqs) != 0 {
		t.Fatalf("must not create room or mint token when blocked: create=%d tokens=%d", fp.createCalled, len(fp.tokenReqs))
	}

	// 2. Same host calling create with the SAME room_id (idempotent re-enter) -> allowed
	recSame := sendCreate(`{"room_id":"oa-mtg-old","room_title":"正在进行的周会","host":{"user_id":"emp_1","name":"张三"}}`)
	if recSame.Code != http.StatusOK || !bytes.Contains(recSame.Body.Bytes(), []byte(`"status":true`)) {
		t.Fatalf("idempotent same room_id should succeed, got %d: %s", recSame.Code, recSame.Body.String())
	}

	// 3. Regular attendee (emp_2, non-admin in oa-mtg-old) creating their own meeting -> allowed
	recOther := sendCreate(`{"room_id":"oa-mtg-emp2","room_title":"李四的会","host":{"user_id":"emp_2","name":"李四"}}`)
	if recOther.Code != http.StatusOK || !bytes.Contains(recOther.Body.Bytes(), []byte(`"status":true`)) {
		t.Fatalf("non-admin attendee creating own room should succeed, got %d: %s", recOther.Code, recOther.Body.String())
	}

	// 4. When single_active_room_per_host is explicitly false -> same host allowed to create new room
	disabled := false
	cfg.Meeting.SingleActiveRoomPerHost = &disabled
	recMulti := sendCreate(`{"room_id":"oa-mtg-multi","room_title":"并发会","host":{"user_id":"emp_1","name":"张三"}}`)
	if recMulti.Code != http.StatusOK || !bytes.Contains(recMulti.Body.Bytes(), []byte(`"status":true`)) {
		t.Fatalf("should allow multiple rooms when switch disabled, got %d: %s", recMulti.Code, recMulti.Body.String())
	}
}

func TestCreateMeetingHostHeadPhotoFallback(t *testing.T) {
	cfg := testConfig()
	fp := &fakePNM{}
	st := &memStore{}
	mh := NewMeetingHandler(cfg, fp, st)

	body := []byte(`{"room_id":"oa-mtg-photo","room_title":"头像测试","host":{"user_id":"4616","name":"刘晓晨","headphoto":"https://img.example.com/4616.jpg"}}`)
	req := httptest.NewRequest(http.MethodPost, "/ext/oa/meeting/create", bytes.NewReader(body))
	req.Header.Set("API-KEY", cfg.PlugNmeet.APIKey)
	req.Header.Set("HASH-SIGNATURE", auth.SignHMAC(cfg.PlugNmeet.Secret, body))
	rec := httptest.NewRecorder()
	mh.HandleCreateMeeting(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	if len(fp.tokenReqs) != 1 || fp.tokenReqs[0].UserInfo.UserMetadata == nil ||
		fp.tokenReqs[0].UserInfo.UserMetadata.ProfilePic != "https://img.example.com/4616.jpg" {
		t.Fatalf("expected headphoto mapped to profile_pic, got %+v", fp.tokenReqs)
	}
}

func TestHandleOrgAvatarsAndCaching(t *testing.T) {
	cfg := testConfig()
	now := time.Unix(1700000000, 0)
	token := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "oa-mtg-av", "4616", "刘晓晨", true, now)

	fp := &fakePNM{
		activeRoom: &pnm.ActiveRoomInfo{
			RoomInfo: pnm.RoomInfo{RoomID: "oa-mtg-av", SID: "sid-av"},
			Participants: []pnm.ActiveParticipant{
				{Identity: "4616", ExUserID: "4616", Name: "刘晓晨", IsAdmin: true},
				{Identity: "3354", ExUserID: "3354", Name: "刘启宏"},
				{Identity: "5000", ExUserID: "5000", Name: "无头像"},
			},
		},
	}
	foa := &fakeOA{
		orgQueryFn: func(params oa.OrgQueryParams) (*oa.OrgQueryResult, error) {
			switch params.Keyword {
			case "刘晓晨":
				return &oa.OrgQueryResult{
					Users: []oa.OrgUser{
						{UserID: "4616", Name: "刘晓晨", Avatar: "https://img.example.com/4616.jpg"},
						{UserID: "9999", Name: "刘晓晨", Avatar: "https://img.example.com/other.jpg"},
					},
				}, nil
			case "无头像":
				return &oa.OrgQueryResult{
					Users: []oa.OrgUser{
						{UserID: "5000", Name: "无头像", Avatar: ""},
					},
				}, nil
			default:
				return &oa.OrgQueryResult{}, nil
			}
		},
	}
	st := &memStore{
		rooms: map[string]store.RoomHookMeta{
			"oa-mtg-av": {RoomID: "oa-mtg-av", JGBH: "1000000001"},
		},
	}
	ch := NewClientHandler(cfg, fp, foa, st)
	ch.now = func() time.Time { return now }

	callAvatars := func(payload string) map[string]string {
		req := httptest.NewRequest(http.MethodPost, "/ext/client/org/avatars", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		ch.HandleOrgAvatars(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
		}
		var out struct {
			Status  bool              `json:"status"`
			Avatars map[string]string `json:"avatars"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		if !out.Status {
			t.Fatalf("expected status=true, body=%s", rec.Body.String())
		}
		return out.Avatars
	}

	reqBody := `{"users":[{"user_id":"4616","name":"刘晓晨"},{"user_id":"5000","name":"无头像"},{"user_id":"8888","name":"不在会人员"},{"user_id":"guest-abc","name":"外部访客"}]}`
	av1 := callAvatars(reqBody)
	if av1["4616"] != "https://img.example.com/4616.jpg" {
		t.Fatalf("expected exact user_id avatar match, got %+v", av1)
	}
	if _, exists := av1["5000"]; exists {
		t.Fatalf("user without avatar should not appear in avatars map: %+v", av1)
	}
	if _, exists := av1["8888"]; exists {
		t.Fatalf("non-room user should be rejected: %+v", av1)
	}
	if _, exists := av1["guest-abc"]; exists {
		t.Fatalf("guest user should be skipped: %+v", av1)
	}
	if foa.orgCalls != 2 {
		t.Fatalf("expected 2 OA queries on first miss (4616 + 5000, non-room & guest skipped), got %d", foa.orgCalls)
	}

	// Second call should hit Redis cache for both positive (4616) and negative (5000) results -> 0 extra OA queries
	av2 := callAvatars(reqBody)
	if av2["4616"] != "https://img.example.com/4616.jpg" {
		t.Fatalf("expected cached avatar on second call, got %+v", av2)
	}
	if foa.orgCalls != 2 {
		t.Fatalf("expected 0 additional OA queries due to positive+negative cache, got total %d", foa.orgCalls)
	}
}

func TestHandleOrgAvatarsSingleflight(t *testing.T) {
	cfg := testConfig()
	now := time.Unix(1700000000, 0)
	token := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "oa-mtg-sf", "4616", "刘晓晨", true, now)

	fp := &fakePNM{
		activeRoom: &pnm.ActiveRoomInfo{
			RoomInfo: pnm.RoomInfo{RoomID: "oa-mtg-sf", SID: "sid-sf"},
			Participants: []pnm.ActiveParticipant{
				{Identity: "4616", ExUserID: "4616", Name: "刘晓晨", IsAdmin: true},
			},
		},
	}
	foa := &fakeOA{
		orgQueryFn: func(_ oa.OrgQueryParams) (*oa.OrgQueryResult, error) {
			time.Sleep(40 * time.Millisecond)
			return &oa.OrgQueryResult{
				Users: []oa.OrgUser{{UserID: "4616", Name: "刘晓晨", Avatar: "https://img.example.com/4616.jpg"}},
			}, nil
		},
	}
	ch := NewClientHandler(cfg, fp, foa, &memStore{})
	ch.now = func() time.Time { return now }

	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/ext/client/org/avatars", strings.NewReader(`{"users":[{"user_id":"4616","name":"刘晓晨"}]}`))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			ch.HandleOrgAvatars(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://img.example.com/4616.jpg") {
				errs <- errors.New("unexpected response: " + rec.Body.String())
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if foa.orgCalls != 1 {
		t.Fatalf("expected singleflight to coalesce %d concurrent cold lookups into 1 OA query, got %d", callers, foa.orgCalls)
	}
}

func TestCreateMeeting_HostConflictRejoinAndVoluntaryLeave(t *testing.T) {
	cfg := testConfig() // default HostConflictAction == "rejoin"
	now := time.Unix(1765422000, 0).UTC()
	st := &memStore{}
	_ = st.SaveRoom(context.Background(), store.RoomHookMeta{
		RoomID:      "oa-mtg-old",
		OAMeetingID: "OA_OLD",
		RoomTitle:   "正在进行的周会",
		CreatedBy:   "emp_1",
	})

	// Host emp_1 crashed/disconnected unexpectedly (no longer in Participants),
	// while attendee emp_2 is still in oa-mtg-old.
	fp := &fakePNM{
		activeRooms: []*pnm.ActiveRoomInfo{
			{
				RoomInfo: pnm.RoomInfo{RoomID: "oa-mtg-old", SID: "sid-old", RoomTitle: "正在进行的周会"},
				Participants: []pnm.ActiveParticipant{
					{Identity: "emp_2", ExUserID: "emp_2", Name: "李四", IsAdmin: false},
				},
			},
		},
	}

	currentNow := now
	mh := NewMeetingHandler(cfg, fp, st)
	mh.now = func() time.Time { return currentNow }
	ch := NewClientHandler(cfg, fp, &fakeOA{}, st)
	ch.now = func() time.Time { return currentNow }

	sendCreate := func(bodyStr string) *httptest.ResponseRecorder {
		b := []byte(bodyStr)
		req := httptest.NewRequest(http.MethodPost, "/ext/oa/meeting/create", bytes.NewReader(b))
		req.Header.Set("API-KEY", cfg.PlugNmeet.APIKey)
		req.Header.Set("HASH-SIGNATURE", auth.SignHMAC(cfg.PlugNmeet.Secret, b))
		rec := httptest.NewRecorder()
		mh.HandleCreateMeeting(rec, req)
		return rec
	}

	// 1. Default "rejoin" mode: host clicks start after crash -> seamlessly re-issues token for oa-mtg-old
	recRejoin := sendCreate(`{"room_id":"oa-mtg-new-1","room_title":"新会","host":{"user_id":"emp_1","name":"张三"}}`)
	if recRejoin.Code != http.StatusOK {
		t.Fatalf("expected 200 on rejoin, got %d: %s", recRejoin.Code, recRejoin.Body.String())
	}
	var rejoinResp struct {
		Status bool `json:"status"`
		Data   struct {
			RoomID      string `json:"room_id"`
			SID         string `json:"sid"`
			OAMeetingID string `json:"oa_meeting_id"`
			Rejoined    bool   `json:"rejoined"`
			AccessToken string `json:"access_token"`
			JoinURL     string `json:"join_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recRejoin.Body.Bytes(), &rejoinResp); err != nil {
		t.Fatalf("unmarshal rejoin resp: %v", err)
	}
	if !rejoinResp.Status || !rejoinResp.Data.Rejoined || rejoinResp.Data.RoomID != "oa-mtg-old" || rejoinResp.Data.OAMeetingID != "OA_OLD" || rejoinResp.Data.AccessToken == "" {
		t.Fatalf("unexpected rejoin resp: %+v", rejoinResp)
	}
	if fp.createCalled != 0 || len(fp.tokenReqs) != 1 || fp.tokenReqs[0].RoomID != "oa-mtg-old" || !fp.tokenReqs[0].UserInfo.IsAdmin {
		t.Fatalf("expected 0 room creates and 1 admin token for oa-mtg-old, create=%d tokens=%+v", fp.createCalled, fp.tokenReqs)
	}

	// 2. Non-admin attendee calling /ext/client/meeting/host-left -> 403 Forbidden
	attendeeTok := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "oa-mtg-old", "emp_2", "李四", false, currentNow)
	reqNonAdmin := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/host-left", nil)
	reqNonAdmin.Header.Set("Authorization", "Bearer "+attendeeTok)
	recNonAdmin := httptest.NewRecorder()
	ch.HandleHostLeft(recNonAdmin, reqNonAdmin)
	if recNonAdmin.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for non-admin host-left, got %d: %s", recNonAdmin.Code, recNonAdmin.Body.String())
	}

	// 2b. Another promoted co-host leaving must NOT override the primary host's rejoin state
	coHostTok := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "oa-mtg-old", "emp_cohost", "副主持", true, currentNow)
	reqCoHostLeft := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/host-left", nil)
	reqCoHostLeft.Header.Set("Authorization", "Bearer "+coHostTok)
	recCoHostLeft := httptest.NewRecorder()
	ch.HandleHostLeft(recCoHostLeft, reqCoHostLeft)
	if recCoHostLeft.Code != http.StatusOK {
		t.Fatalf("expected 200 for co-host leave, got %d", recCoHostLeft.Code)
	}
	recStillRejoin := sendCreate(`{"room_id":"oa-mtg-new-2","room_title":"新会2","host":{"user_id":"emp_1","name":"张三"}}`)
	if recStillRejoin.Code != http.StatusOK || !strings.Contains(recStillRejoin.Body.String(), `"rejoined":true`) {
		t.Fatalf("co-host leaving must not disable primary host rejoin: %s", recStillRejoin.Body.String())
	}

	// 3. Host voluntarily clicks "Leave only" -> POST /ext/client/meeting/host-left marks per-user timestamp
	hostTok := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "oa-mtg-old", "emp_1", "张三", true, currentNow)
	reqHostLeft := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/host-left", nil)
	reqHostLeft.Header.Set("Authorization", "Bearer "+hostTok)
	recHostLeft := httptest.NewRecorder()
	ch.HandleHostLeft(recHostLeft, reqHostLeft)
	if recHostLeft.Code != http.StatusOK {
		t.Fatalf("expected 200 for host-left, got %d: %s", recHostLeft.Code, recHostLeft.Body.String())
	}
	metaAfterLeft, _ := st.GetRoom(context.Background(), "oa-mtg-old")
	if metaAfterLeft == nil || metaAfterLeft.VoluntarilyLeftUsers["emp_1"] != currentNow.Unix() {
		t.Fatalf("expected VoluntarilyLeftUsers[emp_1] set in store, got %+v", metaAfterLeft)
	}

	// 4. Even if LiveKit still briefly reports emp_1 online 3s after leaving (grace window),
	// starting a brand-new meeting must still succeed instead of pulling host back to old room.
	fp.activeRooms[0].Participants = append(fp.activeRooms[0].Participants, pnm.ActiveParticipant{
		Identity: "emp_1", ExUserID: "emp_1", Name: "张三", IsAdmin: true,
	})
	currentNow = currentNow.Add(3 * time.Second)
	recNew := sendCreate(`{"room_id":"oa-mtg-brand-new","room_title":"第二场会","host":{"user_id":"emp_1","name":"张三"}}`)
	if recNew.Code != http.StatusOK {
		t.Fatalf("expected 200 on new room within voluntary-leave grace window, got %d: %s", recNew.Code, recNew.Body.String())
	}
	var newResp struct {
		Status bool `json:"status"`
		Data   struct {
			RoomID   string `json:"room_id"`
			Rejoined bool   `json:"rejoined"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recNew.Body.Bytes(), &newResp); err != nil {
		t.Fatalf("unmarshal new resp: %v", err)
	}
	if !newResp.Status || newResp.Data.Rejoined || newResp.Data.RoomID != "oa-mtg-brand-new" || fp.createCalled != 1 {
		t.Fatalf("expected brand-new room created, got resp=%+v createCalled=%d", newResp, fp.createCalled)
	}

	// 5. After grace window (>15s), if host is still/again online as admin in oa-mtg-old,
	// conflict check triggers rejoin and clears emp_1's voluntary leave entry (preserving co-host's).
	currentNow = currentNow.Add(20 * time.Second)
	recOnline := sendCreate(`{"room_id":"oa-mtg-another","room_title":"又一场会","host":{"user_id":"emp_1","name":"张三"}}`)
	if recOnline.Code != http.StatusOK || !strings.Contains(recOnline.Body.String(), `"rejoined":true`) || !strings.Contains(recOnline.Body.String(), `"room_id":"oa-mtg-old"`) {
		t.Fatalf("expected rejoin to oa-mtg-old when host is online admin past grace window, got %d: %s", recOnline.Code, recOnline.Body.String())
	}
	metaCleared, _ := st.GetRoom(context.Background(), "oa-mtg-old")
	if metaCleared == nil || metaCleared.VoluntarilyLeftUsers["emp_1"] != 0 || metaCleared.VoluntarilyLeftUsers["emp_cohost"] == 0 {
		t.Fatalf("expected emp_1 cleared and emp_cohost preserved, got %+v", metaCleared)
	}

	// 6. Calling host-left for an ended/non-existent room with no Redis meta must NOT write orphan metadata
	endedTok := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "oa-mtg-ended", "emp_1", "张三", true, currentNow)
	reqEnded := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/host-left", nil)
	reqEnded.Header.Set("Authorization", "Bearer "+endedTok)
	recEnded := httptest.NewRecorder()
	ch.HandleHostLeft(recEnded, reqEnded)
	if recEnded.Code != http.StatusOK {
		t.Fatalf("expected 200 no-op for ended room, got %d: %s", recEnded.Code, recEnded.Body.String())
	}
	if orphan, _ := st.GetRoom(context.Background(), "oa-mtg-ended"); orphan != nil {
		t.Fatalf("must not create orphan Redis meta for inactive room, got %+v", orphan)
	}
}

func TestCreateMeetingHostClientType(t *testing.T) {
	cfg := testConfig()
	fp := &fakePNM{}
	st := &memStore{}
	mh := NewMeetingHandler(cfg, fp, st)

	send := func(bodyStr string) *httptest.ResponseRecorder {
		b := []byte(bodyStr)
		req := httptest.NewRequest(http.MethodPost, "/ext/oa/meeting/create", bytes.NewReader(b))
		req.Header.Set("API-KEY", cfg.PlugNmeet.APIKey)
		req.Header.Set("HASH-SIGNATURE", auth.SignHMAC(cfg.PlugNmeet.Secret, b))
		rec := httptest.NewRecorder()
		mh.HandleCreateMeeting(rec, req)
		return rec
	}

	// String "HYBRID_WEB" -> ClientTypeHybridWeb (1)
	rec1 := send(`{"room_id":"oa-mtg-ct1","room_title":"移动端会1","host":{"user_id":"emp_1","name":"张三","client_type":"HYBRID_WEB"}}`)
	if rec1.Code != http.StatusOK || len(fp.tokenReqs) != 1 || fp.tokenReqs[0].UserInfo.ClientType != pnm.ClientTypeHybridWeb {
		t.Fatalf("expected HYBRID_WEB client_type=1, code=%d reqs=%+v", rec1.Code, fp.tokenReqs)
	}

	// Integer 1 -> ClientTypeHybridWeb (1)
	rec2 := send(`{"room_id":"oa-mtg-ct2","room_title":"移动端会2","host":{"user_id":"emp_2","name":"李四","client_type":1}}`)
	if rec2.Code != http.StatusOK || len(fp.tokenReqs) != 2 || fp.tokenReqs[1].UserInfo.ClientType != pnm.ClientTypeHybridWeb {
		t.Fatalf("expected numeric client_type=1, code=%d reqs=%+v", rec2.Code, fp.tokenReqs)
	}

	// Invalid client_type -> 400
	recBad := send(`{"room_id":"oa-mtg-ct3","room_title":"非法","host":{"user_id":"emp_3","name":"王五","client_type":"UNKNOWN"}}`)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid client_type, got %d: %s", recBad.Code, recBad.Body.String())
	}
}

func TestMobileCreateAndPublicJoinHybrid(t *testing.T) {
	cfg := testConfig()
	fp := &fakePNM{}
	st := &memStore{}
	mh := NewMeetingHandler(cfg, fp, st)
	ch := NewClientHandler(cfg, fp, &fakeOA{}, st)

	// 1. Disabled when mobile_passcode is empty -> 403
	reqOff := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/mobile-create", strings.NewReader(`{"passcode":"123","name":"张三"}`))
	recOff := httptest.NewRecorder()
	mh.HandleMobileCreateMeeting(recOff, reqOff)
	if recOff.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when mobile_passcode empty, got %d", recOff.Code)
	}

	// 2. Wrong passcode -> 401
	cfg.Meeting.MobilePasscode = "corp-2026"
	reqWrong := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/mobile-create", strings.NewReader(`{"passcode":"bad","name":"张三"}`))
	recWrong := httptest.NewRecorder()
	mh.HandleMobileCreateMeeting(recWrong, reqWrong)
	if recWrong.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on wrong passcode, got %d", recWrong.Code)
	}

	// 3. Valid passcode -> creates 9-digit room, generates share_code, defaults to HYBRID_WEB (1)
	reqOK := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/mobile-create", strings.NewReader(`{"passcode":"corp-2026","user_id":"mob_u1","name":"张三"}`))
	recOK := httptest.NewRecorder()
	mh.HandleMobileCreateMeeting(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("expected 200 on mobile-create, got %d: %s", recOK.Code, recOK.Body.String())
	}
	var createRes struct {
		Status bool `json:"status"`
		Data   struct {
			RoomID      string `json:"room_id"`
			RoomTitle   string `json:"room_title"`
			ShareCode   string `json:"share_code"`
			ShareURL    string `json:"share_url"`
			AccessToken string `json:"access_token"`
			JoinURL     string `json:"join_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(recOK.Body.Bytes(), &createRes); err != nil {
		t.Fatalf("unmarshal mobile-create: %v", err)
	}
	if !createRes.Status || len(createRes.Data.RoomID) != 9 || createRes.Data.ShareCode == "" || createRes.Data.JoinURL == "" {
		t.Fatalf("unexpected mobile-create resp: %+v", createRes)
	}
	if len(fp.tokenReqs) != 1 || fp.tokenReqs[0].UserInfo.ClientType != pnm.ClientTypeHybridWeb {
		t.Fatalf("expected default HYBRID_WEB token, got %+v", fp.tokenReqs)
	}

	// 4. Guest joining via public-join with client_type="HYBRID_WEB" gets HYBRID_WEB token + join_url
	fp.activeRoom = &pnm.ActiveRoomInfo{
		RoomInfo: pnm.RoomInfo{RoomID: createRes.Data.RoomID, SID: "sid-001", RoomTitle: createRes.Data.RoomTitle},
	}
	joinBody, _ := json.Marshal(map[string]any{
		"room_id":     createRes.Data.RoomID,
		"code":        createRes.Data.ShareCode,
		"name":        "李四",
		"client_type": "HYBRID_WEB",
	})
	reqJoin := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/public-join", bytes.NewReader(joinBody))
	recJoin := httptest.NewRecorder()
	ch.HandlePublicMeetingJoin(recJoin, reqJoin)
	if recJoin.Code != http.StatusOK {
		t.Fatalf("expected 200 on public-join, got %d: %s", recJoin.Code, recJoin.Body.String())
	}
	if len(fp.tokenReqs) != 2 || fp.tokenReqs[1].UserInfo.ClientType != pnm.ClientTypeHybridWeb {
		t.Fatalf("expected guest HYBRID_WEB token, got %+v", fp.tokenReqs)
	}
	if !strings.Contains(recJoin.Body.String(), `"join_url":"https://meet.example.com/?access_token=`) {
		t.Fatalf("expected join_url in public-join resp, got %s", recJoin.Body.String())
	}
}
