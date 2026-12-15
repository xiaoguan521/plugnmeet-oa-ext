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
