package handler

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"plugnmeet-oa-ext/internal/pnm"
)

func TestShareMeetingFlow(t *testing.T) {
	cfg := testConfig()
	now := time.Now()
	st := &memStore{}
	fp := &fakePNM{
		activeRoom: &pnm.ActiveRoomInfo{
			RoomInfo: pnm.RoomInfo{
				RoomID:    "room-share-01",
				SID:       "sid-share-01",
				RoomTitle: "周例会",
			},
			Participants: []pnm.ActiveParticipant{
				{Identity: "emp_1001", Name: "张三", IsAdmin: true},
				{Identity: "emp_1002", Name: "李四", IsAdmin: false},
			},
		},
	}
	ch := NewClientHandler(cfg, fp, &fakeOA{}, st)

	// 1. Non-admin participant in room can obtain share info (generates code).
	tokMember := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "room-share-01", "emp_1002", "李四", false, now)
	req1 := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/share-info", nil)
	req1.Header.Set("Authorization", "Bearer "+tokMember)
	rec1 := httptest.NewRecorder()
	ch.HandleShareInfo(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("share-info expected 200, got %d: %s", rec1.Code, rec1.Body.String())
	}

	var res1 struct {
		Status bool `json:"status"`
		Data   struct {
			RoomID    string `json:"room_id"`
			RoomTitle string `json:"room_title"`
			ShareCode string `json:"share_code"`
			SharePath string `json:"share_path"`
			ShareURL  string `json:"share_url"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec1.Body.Bytes(), &res1); err != nil {
		t.Fatalf("unmarshal share-info: %v", err)
	}
	if !res1.Status || len(res1.Data.ShareCode) != shareCodeLength {
		t.Fatalf("unexpected share-info response: %+v", res1)
	}
	if !strings.Contains(res1.Data.SharePath, "/assets/join.html?room_id=room-share-01&code="+res1.Data.ShareCode) {
		t.Fatalf("unexpected share_path: %s", res1.Data.SharePath)
	}

	// 2. Second call by host reuses the exact same share_code so earlier links stay valid.
	tokHost := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "room-share-01", "emp_1001", "张三", true, now)
	req2 := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/share-info", nil)
	req2.Header.Set("Authorization", "Bearer "+tokHost)
	rec2 := httptest.NewRecorder()
	ch.HandleShareInfo(rec2, req2)
	var res2 struct {
		Data struct {
			ShareCode string `json:"share_code"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec2.Body.Bytes(), &res2)
	if res2.Data.ShareCode != res1.Data.ShareCode {
		t.Fatalf("expected reused share_code %q, got %q", res1.Data.ShareCode, res2.Data.ShareCode)
	}

	// 3. Outsider not in room is rejected from generating share info.
	tokOutsider := signTestJWT(cfg.PlugNmeet.Secret, cfg.PlugNmeet.APIKey, "room-share-01", "emp_9999", "路人", false, now)
	reqOut := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/share-info", nil)
	reqOut.Header.Set("Authorization", "Bearer "+tokOutsider)
	recOut := httptest.NewRecorder()
	ch.HandleShareInfo(recOut, reqOut)
	if recOut.Code != http.StatusForbidden {
		t.Fatalf("outsider share-info expected 403, got %d", recOut.Code)
	}

	// 4. Public info succeeds with valid code and rejects wrong code.
	infoOK := httptest.NewRequest(http.MethodGet, "/ext/client/meeting/public-info?room_id=room-share-01&code="+res1.Data.ShareCode, nil)
	infoOK.RemoteAddr = "10.0.0.1:1234"
	recInfoOK := httptest.NewRecorder()
	ch.HandlePublicMeetingInfo(recInfoOK, infoOK)
	if recInfoOK.Code != http.StatusOK {
		t.Fatalf("public-info valid expected 200, got %d: %s", recInfoOK.Code, recInfoOK.Body.String())
	}

	infoBad := httptest.NewRequest(http.MethodGet, "/ext/client/meeting/public-info?room_id=room-share-01&code=wrongcode", nil)
	infoBad.RemoteAddr = "10.0.0.1:1234"
	recInfoBad := httptest.NewRecorder()
	ch.HandlePublicMeetingInfo(recInfoBad, infoBad)
	if recInfoBad.Code != http.StatusForbidden {
		t.Fatalf("public-info wrong code expected 403, got %d", recInfoBad.Code)
	}

	// 5. Public join with valid code issues non-admin guest token.
	joinBody, _ := json.Marshal(map[string]string{
		"room_id": "room-share-01",
		"code":    res1.Data.ShareCode,
		"name":    "外部嘉宾王五",
	})
	joinReq := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/public-join", bytes.NewReader(joinBody))
	joinReq.RemoteAddr = "10.0.0.2:1234"
	recJoin := httptest.NewRecorder()
	ch.HandlePublicMeetingJoin(recJoin, joinReq)
	if recJoin.Code != http.StatusOK {
		t.Fatalf("public-join expected 200, got %d: %s", recJoin.Code, recJoin.Body.String())
	}
	if len(fp.tokenReqs) != 1 {
		t.Fatalf("expected 1 GetJoinToken call, got %d", len(fp.tokenReqs))
	}
	issued := fp.tokenReqs[0]
	if issued.UserInfo.IsAdmin {
		t.Fatalf("guest token MUST NOT have admin privilege")
	}
	if !strings.HasPrefix(issued.UserInfo.UserID, "guest_") {
		t.Fatalf("expected guest_ prefix user_id, got %q", issued.UserInfo.UserID)
	}
	if issued.UserInfo.Name != "外部嘉宾王五" {
		t.Fatalf("unexpected guest name: %q", issued.UserInfo.Name)
	}

	// 6. Public join with empty name returns 400.
	badNameBody := []byte(`{"room_id":"room-share-01","code":"` + res1.Data.ShareCode + `","name":"   "}`)
	badNameReq := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/public-join", bytes.NewReader(badNameBody))
	badNameReq.RemoteAddr = "10.0.0.2:1234"
	recBadName := httptest.NewRecorder()
	ch.HandlePublicMeetingJoin(recBadName, badNameReq)
	if recBadName.Code != http.StatusBadRequest {
		t.Fatalf("empty name expected 400, got %d", recBadName.Code)
	}

	// 7. Recreated room with same room_id but new SID invalidates previous session's share_code.
	fp.activeRoom.RoomInfo.SID = "sid-share-02"
	staleReq := httptest.NewRequest(http.MethodGet, "/ext/client/meeting/public-info?room_id=room-share-01&code="+res1.Data.ShareCode, nil)
	staleReq.RemoteAddr = "10.0.0.4:1234"
	recStale := httptest.NewRecorder()
	ch.HandlePublicMeetingInfo(recStale, staleReq)
	if recStale.Code != http.StatusForbidden {
		t.Fatalf("stale SID share_code expected 403, got %d", recStale.Code)
	}

	// Generating share-info on the new session rotates share_code.
	reqNewSID := httptest.NewRequest(http.MethodPost, "/ext/client/meeting/share-info", nil)
	reqNewSID.Header.Set("Authorization", "Bearer "+tokHost)
	recNewSID := httptest.NewRecorder()
	ch.HandleShareInfo(recNewSID, reqNewSID)
	var resNewSID struct {
		Data struct {
			ShareCode string `json:"share_code"`
		} `json:"data"`
	}
	_ = json.Unmarshal(recNewSID.Body.Bytes(), &resNewSID)
	if resNewSID.Data.ShareCode == "" || resNewSID.Data.ShareCode == res1.Data.ShareCode {
		t.Fatalf("expected rotated share_code for new SID, got %q (old %q)", resNewSID.Data.ShareCode, res1.Data.ShareCode)
	}

	// 8. Ended room returns 410 Gone.
	fp.activeRoom = nil
	endedReq := httptest.NewRequest(http.MethodGet, "/ext/client/meeting/public-info?room_id=room-share-01&code="+resNewSID.Data.ShareCode, nil)
	endedReq.RemoteAddr = "10.0.0.3:1234"
	recEnded := httptest.NewRecorder()
	ch.HandlePublicMeetingInfo(recEnded, endedReq)
	if recEnded.Code != http.StatusGone {
		t.Fatalf("ended room expected 410, got %d", recEnded.Code)
	}
}

func TestExtractClientIP_PrefersTrustedProxyHeader(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/ext/client/meeting/public-info", nil)
	req.RemoteAddr = "172.18.0.5:54321"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.9")
	req.Header.Set("X-Real-IP", "203.0.113.9")

	if got := extractClientIP(req); got != "203.0.113.9" {
		t.Fatalf("expected X-Real-IP 203.0.113.9, got %q", got)
	}

	req.Header.Del("X-Real-IP")
	if got := extractClientIP(req); got != "203.0.113.9" {
		t.Fatalf("expected rightmost X-Forwarded-For 203.0.113.9, got %q", got)
	}
}
