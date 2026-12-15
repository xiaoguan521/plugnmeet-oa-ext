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
	"plugnmeet-oa-ext/internal/monitor"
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
	mux, fp, ms, _ := newTestAdminMux(true, "pass123")

	loginReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/login", strings.NewReader(`{"username":"opsadmin","password":"pass123"}`))
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	cookie := loginRec.Result().Cookies()[0]

	// 1. Active rooms:
	// - room-live: stale DB JoinedParticipants=9 is overridden by real LiveKit participants=2 (excluding RECORDER_BOT)
	// - room-nats-only: LiveKit has 0 participants yet, but NATS/DB has 1 -> preserve 1 so user in room is not shown as 0
	_ = ms.SaveRoom(context.Background(), store.RoomHookMeta{
		RoomID:       "room-live",
		EmptyTimeout: 300,
	})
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
		{
			RoomInfo: pnm.RoomInfo{
				RoomID:             "room-nats-only",
				SID:                "sid-nats",
				RoomTitle:          "信令在线会议",
				JoinedParticipants: 1,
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
			ServerTime        int64 `json:"server_time"`
			TotalParticipants int64 `json:"total_participants"`
			Rooms             []struct {
				RoomID             string                 `json:"room_id"`
				JoinedParticipants int64                  `json:"joined_participants"`
				EmptyTimeout       uint32                 `json:"empty_timeout"`
				Participants       []adminParticipantItem `json:"participants"`
			} `json:"rooms"`
		} `json:"data"`
	}
	if err := json.Unmarshal(actRec.Body.Bytes(), &actResp); err != nil {
		t.Fatalf("decode active resp: %v", err)
	}
	if actResp.Data.ServerTime <= 0 || actResp.Data.TotalParticipants != 3 || len(actResp.Data.Rooms) != 2 {
		t.Fatalf("unexpected active summary: %+v", actResp.Data)
	}
	if actResp.Data.Rooms[0].JoinedParticipants != 2 || actResp.Data.Rooms[0].EmptyTimeout != 300 || len(actResp.Data.Rooms[0].Participants) != 2 {
		t.Fatalf("expected 2 real active participants and empty_timeout=300, got %+v", actResp.Data.Rooms[0])
	}
	if actResp.Data.Rooms[1].JoinedParticipants != 1 || actResp.Data.Rooms[1].EmptyTimeout != 1800 {
		t.Fatalf("expected NATS fallback=1 and default empty_timeout=1800, got %+v", actResp.Data.Rooms[1])
	}

	// 2. Past rooms:
	// - room-past-1: 3 cumulative users, max 2 concurrent (u1 [1000,3000], u2 [1500,2500], u3 [2800,3500]); RECORDER_BOT ignored
	// - room-running-leak: Go zero ended time "0001-01-01T00:00:00Z" marked is_running=true with empty ended
	// - room-past-no-art: ended without analytics artifact
	fp.pastRoomsRes = &pnm.FetchPastRoomsResult{
		TotalRooms: 3,
		Limit:      20,
		RoomsList: []pnm.PastRoomInfo{
			{
				RoomID:             "room-running-leak",
				RoomSID:            "sid-run",
				RoomTitle:          "进行中漏出记录",
				JoinedParticipants: 1,
				Created:            "2026-12-15T09:10:01Z",
				Ended:              "0001-01-01T00:00:00Z",
			},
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
			"room": {"room_id":"room-past-1","room_total_users":"4","room_ended":"1765708500"},
			"users": [
				{
					"user_id":"u2","name":"李四","is_admin":false,
					"events":[
						{"name":"joined","values":[{"time":"1765707000000"}]},
						{"name":"left","values":[{"time":"1765707600000"}]}
					]
				},
				{
					"user_id":"u1","name":"张三","is_admin":true,"ex_user_id":"oa_1",
					"events":[
						{"name":"joined","values":[{"time":"1765706400000"}]},
						{"name":"left","values":[{"time":"1765708200000"}]}
					]
				},
				{
					"user_id":"u3","name":"王五","is_admin":false,
					"events":[
						{"name":"joined","values":[{"time":"1765708000000"}]},
						{"name":"left","values":[{"time":"1765708500000"}]}
					]
				},
				{
					"user_id":"RECORDER_BOT","name":"Recorder","is_admin":false,
					"events":[
						{"name":"joined","values":[{"time":"1765706400000"}]},
						{"name":"left","values":[{"time":"1765708500000"}]}
					]
				}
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
		if len(pastResp.Data.Rooms) != 3 {
			t.Fatalf("expected 3 past rooms, got %d", len(pastResp.Data.Rooms))
		}
		r0 := pastResp.Data.Rooms[0]
		if !r0.IsRunning || r0.Ended != "" || r0.JoinedParticipants != 1 {
			t.Fatalf("call %d expected running room with cleared zero ended time, got %+v", call, r0)
		}
		r1 := pastResp.Data.Rooms[1]
		if r1.IsRunning || !r1.HasAnalytics || r1.PeakParticipants != 2 || r1.TotalParticipants != 3 || r1.JoinedParticipants != 2 || len(r1.Participants) != 3 || r1.Participants[0].Name != "张三" || !r1.Participants[0].IsAdmin {
			t.Fatalf("call %d unexpected enriched past room 1 (want peak=2 total=3): %+v", call, r1)
		}
		r2 := pastResp.Data.Rooms[2]
		if r2.IsRunning || r2.HasAnalytics || r2.JoinedParticipants != 0 {
			t.Fatalf("call %d unexpected past room 2 without analytics: %+v", call, r2)
		}
	}

	if fp.artifactCalls != 1 {
		t.Fatalf("expected analytics artifact to be fetched once and cached, got %d calls", fp.artifactCalls)
	}
}

func TestAdminMonitorEndpoints(t *testing.T) {
	mux, _, _, h := newTestAdminMux(true, "pass123")
	mon := monitor.NewCollector(monitor.Options{
		DockerSocketPath: "/nonexistent/docker.sock",
	})
	h.SetMonitor(mon)

	loginReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/login", strings.NewReader(`{"username":"opsadmin","password":"pass123"}`))
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	cookie := loginRec.Result().Cookies()[0]

	ovReq := httptest.NewRequest(http.MethodGet, "/ext/admin/api/monitor/overview", nil)
	ovReq.AddCookie(cookie)
	ovRec := httptest.NewRecorder()
	mux.ServeHTTP(ovRec, ovReq)
	if ovRec.Code != http.StatusOK || !strings.Contains(ovRec.Body.String(), `"capabilities"`) {
		t.Fatalf("monitor overview unexpected: %d %s", ovRec.Code, ovRec.Body.String())
	}

	hiReq := httptest.NewRequest(http.MethodGet, "/ext/admin/api/monitor/history?range=6h", nil)
	hiReq.AddCookie(cookie)
	hiRec := httptest.NewRecorder()
	mux.ServeHTTP(hiRec, hiReq)
	if hiRec.Code != http.StatusOK || !strings.Contains(hiRec.Body.String(), `"range":"6h"`) {
		t.Fatalf("monitor history unexpected: %d %s", hiRec.Code, hiRec.Body.String())
	}
}

func TestAdminPastRoomsStats(t *testing.T) {
	mux, fp, _, h := newTestAdminMux(true, "pass123")
	// Fixed time: 2026-12-15 15:00:00 CST (Tuesday)
	fixedNow := time.Date(2026, 12, 15, 15, 0, 0, 0, cstLocation)
	h.now = func() time.Time { return fixedNow }

	makeAnalytics := func(users ...pnm.AnalyticsUserInfo) []byte {
		b, _ := json.Marshal(pnm.AnalyticsResult{
			Room:  &pnm.AnalyticsRoomInfo{RoomTotalUsers: pnm.FlexInt64(len(users))},
			Users: users,
		})
		return b
	}

	fp.artifactFiles = map[string][]byte{
		"art-t1": makeAnalytics(
			pnm.AnalyticsUserInfo{UserID: "u1", ExUserID: "emp_A", Name: "张三", IsAdmin: true},
			pnm.AnalyticsUserInfo{UserID: "u2", ExUserID: "emp_B", Name: "李四"},
			pnm.AnalyticsUserInfo{UserID: "RECORDER_BOT", Name: "Recorder"},
		),
		"art-t2": makeAnalytics(
			pnm.AnalyticsUserInfo{UserID: "u2b", ExUserID: "emp_B", Name: "李四", IsAdmin: true},
			pnm.AnalyticsUserInfo{UserID: "u3", ExUserID: "emp_C", Name: "王五"},
		),
		"art-ops": makeAnalytics(
			pnm.AnalyticsUserInfo{UserID: "ops_1", ExUserID: "ops_admin", Name: "运维"},
		),
		"art-mon": makeAnalytics(
			pnm.AnalyticsUserInfo{UserID: "u1m", ExUserID: "emp_A", Name: "张三", IsAdmin: true},
		),
		"art-nov": makeAnalytics(
			pnm.AnalyticsUserInfo{UserID: "u5", ExUserID: "emp_E", Name: "赵六", IsAdmin: true},
		),
	}

	// Descending order as returned by plugNmeet-server.
	fp.pastRoomsRes = &pnm.FetchPastRoomsResult{
		TotalRooms: 7,
		From:       0,
		Limit:      100,
		RoomsList: []pnm.PastRoomInfo{
			{
				RoomID:          "running-1",
				RoomSID:         "sid-run",
				RoomTitle:       "仍在开会",
				Created:         "2026-12-15T14:30:00+08:00",
				Ended:           "0001-01-01T00:00:00Z",
				AnalyticsFileID: "",
			},
			{
				RoomID:          "ops-1215-test",
				RoomSID:         "sid-ops",
				RoomTitle:       "运维测试会议",
				Created:         "2026-12-15T11:00:00+08:00",
				Ended:           "2026-12-15T11:10:00+08:00",
				AnalyticsFileID: "art-ops",
			},
			{
				RoomID:          "m-today-2",
				RoomSID:         "sid-t2",
				RoomTitle:       "今日会议2",
				Created:         "2026-12-15T10:00:00+08:00",
				Ended:           "2026-12-15T10:30:00+08:00",
				AnalyticsFileID: "art-t2",
			},
			{
				RoomID:          "m-today-1",
				RoomSID:         "sid-t1",
				RoomTitle:       "今日会议1",
				Created:         "2026-12-15T09:00:00+08:00",
				Ended:           "2026-12-15T09:20:00+08:00",
				AnalyticsFileID: "art-t1",
			},
			{
				RoomID:          "m-mon",
				RoomSID:         "sid-mon",
				RoomTitle:       "周一例会",
				Created:         "2026-12-14T09:00:00+08:00",
				Ended:           "2026-12-14T10:00:00+08:00",
				AnalyticsFileID: "art-mon",
			},
			{
				RoomID:             "m-dec-early",
				RoomSID:            "sid-dec",
				RoomTitle:          "月初无分析文件会议",
				Created:            "2026-12-03T14:00:00+08:00",
				Ended:              "2026-12-03T14:15:00+08:00",
				JoinedParticipants: 2,
			},
			{
				RoomID:          "m-nov",
				RoomSID:         "sid-nov",
				RoomTitle:       "上月会议",
				Created:         "2026-11-20T10:00:00+08:00",
				Ended:           "2026-11-20T10:30:00+08:00",
				AnalyticsFileID: "art-nov",
			},
		},
	}

	loginReq := httptest.NewRequest(http.MethodPost, "/ext/admin/api/login", strings.NewReader(`{"username":"opsadmin","password":"pass123"}`))
	loginRec := httptest.NewRecorder()
	mux.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusOK {
		t.Fatalf("login failed: %d", loginRec.Code)
	}
	cookie := loginRec.Result().Cookies()[0]

	fetchStats := func(query string) adminPastStatsResponse {
		req := httptest.NewRequest(http.MethodGet, "/ext/admin/api/rooms/past/stats?"+query, nil)
		req.AddCookie(cookie)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("stats %s failed: %d %s", query, rec.Code, rec.Body.String())
		}
		var body struct {
			Status bool                   `json:"status"`
			Data   adminPastStatsResponse `json:"data"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || !body.Status {
			t.Fatalf("decode stats %s failed: %v %s", query, err, rec.Body.String())
		}
		return body.Data
	}

	// 1. Day view including ops rooms
	dayAll := fetchStats("granularity=day&exclude_ops=0")
	if len(dayAll.Buckets) != pastStatsDayBuckets {
		t.Fatalf("expected %d day buckets, got %d", pastStatsDayBuckets, len(dayAll.Buckets))
	}
	// Today: m-today-1 (2) + m-today-2 (2) + ops-1215-test (1) = 3 meetings, 5 visits, 4 unique (A, B, C, ops_admin)
	if dayAll.Summary.Today.MeetingCount != 3 || dayAll.Summary.Today.ParticipantVisits != 5 || dayAll.Summary.Today.UniqueUsers != 4 {
		t.Fatalf("unexpected today summary (include ops): %+v", dayAll.Summary.Today)
	}
	// Week (Mon 12-14 + Tue 12-15): + m-mon (A) -> 4 meetings, 6 visits, 4 unique (A already counted)
	if dayAll.Summary.Week.MeetingCount != 4 || dayAll.Summary.Week.ParticipantVisits != 6 || dayAll.Summary.Week.UniqueUsers != 4 {
		t.Fatalf("unexpected week summary: %+v", dayAll.Summary.Week)
	}
	// Month (Dec): + m-dec-early (fallback 2 visits, 0 known user IDs) -> 5 meetings, 8 visits, 4 unique
	if dayAll.Summary.Month.MeetingCount != 5 || dayAll.Summary.Month.ParticipantVisits != 8 || dayAll.Summary.Month.UniqueUsers != 4 {
		t.Fatalf("unexpected month summary: %+v", dayAll.Summary.Month)
	}
	// Window (last 30 days: 11-16 ~ 12-15): includes m-nov (E) -> 6 meetings, 9 visits, 5 unique
	if dayAll.Summary.Window.MeetingCount != 6 || dayAll.Summary.Window.ParticipantVisits != 9 || dayAll.Summary.Window.UniqueUsers != 5 {
		t.Fatalf("unexpected 30d window summary: %+v", dayAll.Summary.Window)
	}

	// 2. Day view excluding ops rooms
	dayNoOps := fetchStats("granularity=day&exclude_ops=1")
	if dayNoOps.Summary.Today.MeetingCount != 2 || dayNoOps.Summary.Today.ParticipantVisits != 4 || dayNoOps.Summary.Today.UniqueUsers != 3 {
		t.Fatalf("unexpected today summary (exclude ops): %+v", dayNoOps.Summary.Today)
	}
	if dayNoOps.Summary.Today.TotalDurationSec != (20+30)*60 {
		t.Fatalf("expected today duration 3000s, got %d", dayNoOps.Summary.Today.TotalDurationSec)
	}

	// 3. Week view (12 buckets)
	weekStats := fetchStats("granularity=week&exclude_ops=1")
	if len(weekStats.Buckets) != pastStatsWeekBuckets {
		t.Fatalf("expected %d week buckets, got %d", pastStatsWeekBuckets, len(weekStats.Buckets))
	}
	lastWeekBucket := weekStats.Buckets[len(weekStats.Buckets)-1]
	if lastWeekBucket.Key != "2026-12-14" || lastWeekBucket.MeetingCount != 3 || lastWeekBucket.ParticipantVisits != 5 || lastWeekBucket.UniqueUsers != 3 {
		t.Fatalf("unexpected current week bucket: %+v", lastWeekBucket)
	}

	// 4. Month view (12 buckets)
	monthStats := fetchStats("granularity=month&exclude_ops=1")
	if len(monthStats.Buckets) != pastStatsMonthBuckets {
		t.Fatalf("expected %d month buckets, got %d", pastStatsMonthBuckets, len(monthStats.Buckets))
	}
	novBucket := monthStats.Buckets[len(monthStats.Buckets)-2]
	decBucket := monthStats.Buckets[len(monthStats.Buckets)-1]
	if novBucket.Key != "2026-11" || novBucket.MeetingCount != 1 || novBucket.UniqueUsers != 1 {
		t.Fatalf("unexpected Nov bucket: %+v", novBucket)
	}
	if decBucket.Key != "2026-12" || decBucket.MeetingCount != 4 || decBucket.ParticipantVisits != 7 {
		t.Fatalf("unexpected Dec bucket: %+v", decBucket)
	}
}
