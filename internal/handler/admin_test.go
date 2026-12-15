package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"plugnmeet-oa-ext/internal/config"
	"plugnmeet-oa-ext/internal/pnm"
	"plugnmeet-oa-ext/internal/store"
)

func newTestAdminMux(enabled bool, password string) (*http.ServeMux, *fakePNM, *memStore, *AdminHandler) {
	cfg := testConfig()
	cfg.Admin = config.AdminConfig{
		Enabled:    enabled,
		Username:   "opsadmin",
		Password:   password,
		SessionTTL: time.Hour,
	}
	fp := &fakePNM{}
	ms := &memStore{}
	h := NewAdminHandler(cfg, fp, ms)
	mux := http.NewServeMux()
	h.RegisterRoutes(mux)
	return mux, fp, ms, h
}

func TestAdminDisabledReturns404(t *testing.T) {
	mux, _, _, _ := newTestAdminMux(false, "secret")
	for _, path := range []string{"/ext/admin", "/ext/admin/", "/ext/admin/api/me", "/ext/admin/api/rooms/active"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("disabled admin %s expected 404, got %d", path, rec.Code)
		}
	}
}

func TestAdminLoginLockoutAndSessionFlow(t *testing.T) {
	sum := sha256.Sum256([]byte("SuperStrongPass!"))
	hashPass := "sha256:" + hex.EncodeToString(sum[:])
	mux, fp, ms, _ := newTestAdminMux(true, hashPass)

	// Unauthenticated API access -> 401
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/ext/admin/api/rooms/active", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 before login, got %d", rec.Code)
	}

	// Wrong password 5 times -> 6th locked (429)
	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/ext/admin/api/login", strings.NewReader(`{"username":"opsadmin","password":"wrong"}`))
		req.Header.Set("X-Real-IP", "10.0.0.88")
		r := httptest.NewRecorder()
		mux.ServeHTTP(r, req)
		if r.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i+1, r.Code)
		}
	}
	lockedReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/login", strings.NewReader(`{"username":"opsadmin","password":"SuperStrongPass!"}`))
	lockedReq.Header.Set("X-Real-IP", "10.0.0.88")
	lockedRec := httptest.NewRecorder()
	mux.ServeHTTP(lockedRec, lockedReq)
	if lockedRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after 5 failures, got %d", lockedRec.Code)
	}

	// Valid login from another IP succeeds and sets HttpOnly cookie
	loginReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/login", strings.NewReader(`{"username":"opsadmin","password":"SuperStrongPass!"}`))
	loginReq.Header.Set("X-Real-IP", "10.0.0.99")
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid login, got %d: %s", loginRec.Code, loginRec.Body.String())
	}
	cookies := loginRec.Result().Cookies()
	if len(cookies) == 0 || !cookies[0].HttpOnly {
		t.Fatalf("expected HttpOnly session cookie, got %+v", cookies)
	}
	sessionCookie := cookies[0]

	// Active rooms merges Redis metadata
	fp.activeRooms = []*pnm.ActiveRoomInfo{
		{
			RoomInfo: pnm.RoomInfo{
				RoomID:             "room-100",
				SID:                "sid-100",
				RoomTitle:          "周例会",
				JoinedParticipants: 2,
				IsRecording:        1,
				CreationTime:       1765435000,
			},
			Participants: []pnm.ActiveParticipant{
				{Identity: "emp_1", Name: "张三", IsAdmin: true},
				{Identity: "emp_2", Name: "李四", IsAdmin: false},
			},
		},
	}
	_ = ms.SaveRoom(context.Background(), store.RoomHookMeta{
		RoomID:      "room-100",
		OAMeetingID: "OA_100",
		CreatedBy:   "emp_1",
		JGBH:        "1301100001",
	})

	activeReq := httptest.NewRequest(http.MethodGet, "/ext/admin/api/rooms/active", nil)
	activeReq.AddCookie(sessionCookie)
	activeRec := httptest.NewRecorder()
	mux.ServeHTTP(activeRec, activeReq)
	if activeRec.Code != http.StatusOK {
		t.Fatalf("active rooms expected 200, got %d", activeRec.Code)
	}
	if !strings.Contains(activeRec.Body.String(), `"created_by":"emp_1"`) ||
		!strings.Contains(activeRec.Body.String(), `"jgbh":"1301100001"`) ||
		!strings.Contains(activeRec.Body.String(), `"is_admin":true`) ||
		!strings.Contains(activeRec.Body.String(), `"identity":"emp_1"`) {
		t.Fatalf("expected merged redis metadata and snake_case participants in active rooms response: %s", activeRec.Body.String())
	}

	// End room
	endReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/rooms/end", bytes.NewBufferString(`{"room_id":"room-100"}`))
	endReq.AddCookie(sessionCookie)
	endRec := httptest.NewRecorder()
	mux.ServeHTTP(endRec, endReq)
	if endRec.Code != http.StatusOK || len(fp.endedRoomIDs) != 1 || fp.endedRoomIDs[0] != "room-100" {
		t.Fatalf("end room failed: code=%d ended=%v", endRec.Code, fp.endedRoomIDs)
	}

	// Batch delete recordings (partial failure)
	fp.deleteRecErr = map[string]error{"rec-bad": errors.New("not found")}
	delReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/recordings/delete", bytes.NewBufferString(`{"record_ids":["rec-1","rec-bad","rec-1"]}`))
	delReq.AddCookie(sessionCookie)
	delRec := httptest.NewRecorder()
	mux.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusOK {
		t.Fatalf("batch delete expected 200 on partial success, got %d: %s", delRec.Code, delRec.Body.String())
	}
	var delResp struct {
		Status bool `json:"status"`
		Data   struct {
			Deleted []string            `json:"deleted"`
			Failed  []map[string]string `json:"failed"`
		} `json:"data"`
	}
	if err := json.Unmarshal(delRec.Body.Bytes(), &delResp); err != nil {
		t.Fatalf("decode delete resp: %v", err)
	}
	if len(delResp.Data.Deleted) != 1 || delResp.Data.Deleted[0] != "rec-1" || len(delResp.Data.Failed) != 1 {
		t.Fatalf("unexpected batch delete result: %+v", delResp.Data)
	}

	// Embedded HTML page served
	pageReq := httptest.NewRequest(http.MethodGet, "/ext/admin/", nil)
	pageRec := httptest.NewRecorder()
	mux.ServeHTTP(pageRec, pageReq)
	if pageRec.Code != http.StatusOK || !strings.Contains(pageRec.Body.String(), "视频会议运维管理后台") {
		t.Fatalf("expected embedded admin HTML, got %d", pageRec.Code)
	}

	// Join link + broadcast + quick-create + past rooms + recordings download-url + logout
	jlReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/rooms/join-link", strings.NewReader(`{"room_id":"room-100","name":"管理员"}`))
	jlReq.AddCookie(sessionCookie)
	jlRec := httptest.NewRecorder()
	mux.ServeHTTP(jlRec, jlReq)
	if jlRec.Code != http.StatusOK || !strings.Contains(jlRec.Body.String(), "https://meet.example.com/?access_token=") {
		t.Fatalf("join-link unexpected: %d %s", jlRec.Code, jlRec.Body.String())
	}

	bcReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/rooms/broadcast", strings.NewReader(`{"room_id":"room-100","message":"维护通知","level":"warning"}`))
	bcReq.AddCookie(sessionCookie)
	bcRec := httptest.NewRecorder()
	mux.ServeHTTP(bcRec, bcReq)
	if bcRec.Code != http.StatusOK || len(fp.broadcasts) != 1 || fp.broadcasts[0].NotificationMsg.Type != "NATS_SYSTEM_NOTIFICATION_WARNING" {
		t.Fatalf("broadcast unexpected: %d %+v", bcRec.Code, fp.broadcasts)
	}

	qcReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/rooms/quick-create", strings.NewReader(`{"room_title":"压测会"}`))
	qcReq.AddCookie(sessionCookie)
	qcRec := httptest.NewRecorder()
	mux.ServeHTTP(qcRec, qcReq)
	if qcRec.Code != http.StatusOK || fp.createCalled != 1 {
		t.Fatalf("quick-create unexpected: %d %s", qcRec.Code, qcRec.Body.String())
	}

	dlReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/recordings/download-url", strings.NewReader(`{"record_id":"rec-9"}`))
	dlReq.AddCookie(sessionCookie)
	dlRec := httptest.NewRecorder()
	mux.ServeHTTP(dlRec, dlReq)
	if dlRec.Code != http.StatusOK || !strings.Contains(dlRec.Body.String(), "/download/recording/dl-tok-rec-9") {
		t.Fatalf("download-url unexpected: %d %s", dlRec.Code, dlRec.Body.String())
	}

	// Recordings enrich room_title & exact SID-based room_status
	fp.recordingsRes = &pnm.FetchRecordingsResult{
		TotalRecordings: 2,
		Limit:           20,
		RecordingsList: []pnm.RecordingInfo{
			{RecordID: "rec-live", RoomID: "room-100", RoomSID: "sid-100", FileSize: 12.5, CreationTime: 1765436000},
			{RecordID: "rec-old", RoomID: "room-100", RoomSID: "sid-old", FileSize: 5.0, CreationTime: 1765430000},
		},
	}
	fp.pastRoomsRes = &pnm.FetchPastRoomsResult{
		TotalRooms: 1,
		Limit:      100,
		RoomsList: []pnm.PastRoomInfo{
			{RoomID: "room-100", RoomSID: "sid-old", RoomTitle: "上周旧例会"},
		},
	}
	recListReq := httptest.NewRequest(http.MethodGet, "/ext/admin/api/recordings", nil)
	recListReq.AddCookie(sessionCookie)
	recListRec := httptest.NewRecorder()
	mux.ServeHTTP(recListRec, recListReq)
	if recListRec.Code != http.StatusOK {
		t.Fatalf("recordings list expected 200, got %d", recListRec.Code)
	}
	body := recListRec.Body.String()
	if !strings.Contains(body, `"room_title":"周例会"`) ||
		!strings.Contains(body, `"room_status":"active"`) ||
		!strings.Contains(body, `"room_title":"上周旧例会"`) ||
		!strings.Contains(body, `"room_status":"ended"`) {
		t.Fatalf("expected enriched recording room_title and SID-scoped room_status, got: %s", body)
	}

	logoutReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/logout", nil)
	logoutReq.AddCookie(sessionCookie)
	logoutRec := httptest.NewRecorder()
	mux.ServeHTTP(logoutRec, logoutReq)
	if logoutRec.Code != http.StatusOK {
		t.Fatalf("logout expected 200, got %d", logoutRec.Code)
	}
}

func TestAdminParticipantCounts_ActiveRealtimeAndPastAnalyticsCache(t *testing.T) {
	mux, fp, _, _ := newTestAdminMux(true, "pass123")

	loginReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/login", strings.NewReader(`{"username":"opsadmin","password":"pass123"}`))
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	cookie := loginRec.Result().Cookies()[0]

	// 1. Active room: stale DB JoinedParticipants=9 should be ignored; RECORDER_BOT should be excluded.
	fp.activeRooms = []*pnm.ActiveRoomInfo{
		{
			RoomInfo: pnm.RoomInfo{
				RoomID:             "room-live",
				SID:                "sid-live",
				RoomTitle:          "实时会议",
				JoinedParticipants: 9,
				IsRecording:        1,
			},
			Participants: []pnm.ActiveParticipant{
				{Identity: "u1", Name: "张三", IsAdmin: true},
				{Identity: "u2", Name: "李四", IsAdmin: false},
				{Identity: "RECORDER_BOT", Name: "Recorder", IsAdmin: false},
			},
		},
	}
	actReq := httptest.NewRequest(http.MethodGet, "/ext/admin/api/rooms/active", nil)
	actReq.AddCookie(cookie)
	actRec := httptest.NewRecorder()
	mux.ServeHTTP(actRec, actReq)
	if actRec.Code != http.StatusOK {
		t.Fatalf("active expected 200, got %d", actRec.Code)
	}
	var actResp struct {
		Data struct {
			TotalParticipants int64 `json:"total_participants"`
			Rooms             []struct {
				JoinedParticipants int64                  `json:"joined_participants"`
				Participants       []adminParticipantItem `json:"participants"`
			} `json:"rooms"`
		} `json:"data"`
	}
	if err := json.Unmarshal(actRec.Body.Bytes(), &actResp); err != nil {
		t.Fatalf("decode active resp: %v", err)
	}
	if actResp.Data.TotalParticipants != 2 || len(actResp.Data.Rooms) != 1 || actResp.Data.Rooms[0].JoinedParticipants != 2 || len(actResp.Data.Rooms[0].Participants) != 2 {
		t.Fatalf("expected 2 real active participants excluding RECORDER_BOT, got %+v", actResp.Data)
	}

	// 2. Past rooms: DB joined_participants is 0, real count comes from analytics artifact and is cached.
	fp.pastRoomsRes = &pnm.FetchPastRoomsResult{
		TotalRooms: 2,
		Limit:      20,
		RoomsList: []pnm.PastRoomInfo{
			{
				RoomID:             "room-past-1",
				RoomSID:            "sid-past-1",
				RoomTitle:          "已结束例会",
				JoinedParticipants: 0,
				Created:            "2026-12-14T10:00:00Z",
				Ended:              "2026-12-14T10:35:00Z",
				AnalyticsFileID:    "art-1",
			},
			{
				RoomID:             "room-past-no-art",
				RoomSID:            "sid-past-2",
				RoomTitle:          "无统计文件会议",
				JoinedParticipants: 0,
				Created:            "2026-12-13T10:00:00Z",
				Ended:              "2026-12-13T10:10:00Z",
			},
		},
	}
	fp.artifactFiles = map[string][]byte{
		"art-1": []byte(`{
			"room": {"room_id":"room-past-1","room_total_users":"4"},
			"users": [
				{"user_id":"u2","name":"李四","is_admin":false},
				{"user_id":"u1","name":"张三","is_admin":true,"ex_user_id":"oa_1"},
				{"user_id":"u3","name":"王五","is_admin":false},
				{"user_id":"RECORDER_BOT","name":"Recorder","is_admin":false}
			]
		}`),
	}

	for call := 1; call <= 2; call++ {
		pastReq := httptest.NewRequest(http.MethodGet, "/ext/admin/api/rooms/past", nil)
		pastReq.AddCookie(cookie)
		pastRec := httptest.NewRecorder()
		mux.ServeHTTP(pastRec, pastReq)
		if pastRec.Code != http.StatusOK {
			t.Fatalf("call %d past rooms expected 200, got %d", call, pastRec.Code)
		}
		var pastResp struct {
			Data struct {
				Rooms []adminPastRoomItem `json:"rooms"`
			} `json:"data"`
		}
		if err := json.Unmarshal(pastRec.Body.Bytes(), &pastResp); err != nil {
			t.Fatalf("decode past resp: %v", err)
		}
		if len(pastResp.Data.Rooms) != 2 {
			t.Fatalf("expected 2 past rooms, got %d", len(pastResp.Data.Rooms))
		}
		r1 := pastResp.Data.Rooms[0]
		if !r1.HasAnalytics || r1.JoinedParticipants != 3 || len(r1.Participants) != 3 || r1.Participants[0].Name != "张三" || !r1.Participants[0].IsAdmin {
			t.Fatalf("call %d unexpected enriched past room 1: %+v", call, r1)
		}
		r2 := pastResp.Data.Rooms[1]
		if r2.HasAnalytics || r2.JoinedParticipants != 0 {
			t.Fatalf("call %d unexpected past room 2 without analytics: %+v", call, r2)
		}
	}

	if fp.artifactCalls != 1 {
		t.Fatalf("expected analytics artifact to be fetched once and cached, got %d calls", fp.artifactCalls)
	}
}
