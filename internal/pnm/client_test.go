package pnm

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestGetActiveRoomsInfo_NotFoundAndParticipantsParse(t *testing.T) {
	mode := "empty"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/auth/room/getActiveRoomsInfo" {
			http.NotFound(w, r)
			return
		}
		if mode == "empty" {
			_, _ = w.Write([]byte(`{"status":false,"msg":"no active room found","status_code":"NOT_FOUND"}`))
			return
		}
		_, _ = w.Write([]byte(`{
			"status": true,
			"msg": "success",
			"status_code": "SUCCESS",
			"rooms": [
				{
					"room_info": {"room_id":"mtg-1","sid":"sid-1","room_title":"例会"},
					"participants_info": [
						{"identity":"u1","name":"张三","metadata":"{\"is_admin\":true,\"ex_user_id\":\"oa_u1\"}"},
						{"identity":"u2","name":"李四","metadata":"{\"is_admin\":false,\"ex_user_id\":\"oa_u2\"}"}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, "plugnmeet", "sec", 5*time.Second)

	rooms, err := c.GetActiveRoomsInfo(context.Background())
	if err != nil {
		t.Fatalf("NOT_FOUND should not return error, got: %v", err)
	}
	if len(rooms) != 0 {
		t.Fatalf("expected 0 rooms, got %d", len(rooms))
	}

	mode = "active"
	rooms, err = c.GetActiveRoomsInfo(context.Background())
	if err != nil {
		t.Fatalf("active rooms parse failed: %v", err)
	}
	if len(rooms) != 1 || !rooms[0].HasAdminUser("u1") || !rooms[0].HasAdminUser("oa_u1") || rooms[0].HasAdminUser("u2") {
		t.Fatalf("unexpected active rooms admin detection: %+v", rooms)
	}
}

func TestAdminClientAPIs_ProtojsonStringsAndNotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/auth/room/endRoom":
			_, _ = w.Write([]byte(`{"status":true,"msg":"success","status_code":"SUCCESS"}`))
		case "/auth/room/broadcastToRoom":
			_, _ = w.Write([]byte(`{"status":true,"msg":"success","status_code":"SUCCESS"}`))
		case "/auth/room/fetchPastRooms":
			_, _ = w.Write([]byte(`{
				"status":true,"msg":"success","status_code":"SUCCESS",
				"result":{
					"total_rooms":"2","from":0,"limit":20,"order_by":"DESC",
					"rooms_list":[{"room_id":"r1","room_title":"周会","joined_participants":"5","created":"2026-12-14 10:00:00","ended":"2026-12-14 11:00:00"}]
				}
			}`))
		case "/auth/recording/fetch":
			_, _ = w.Write([]byte(`{
				"status":true,"msg":"success","status_code":"SUCCESS",
				"result":{
					"total_recordings":"1","from":0,"limit":20,"order_by":"DESC",
					"recordings_list":[{"record_id":"rec-1","room_id":"r1","file_size":42.5,"creation_time":"1765435200"}]
				}
			}`))
		case "/auth/recording/getDownloadToken":
			_, _ = w.Write([]byte(`{"status":true,"msg":"success","status_code":"SUCCESS","token":"dl-abc"}`))
		case "/auth/recording/delete":
			_, _ = w.Write([]byte(`{"status":true,"msg":"success","status_code":"SUCCESS"}`))
		case "/auth/artifact/getDownloadToken":
			_, _ = w.Write([]byte(`{"status":true,"msg":"success","status_code":"SUCCESS","token":"art-tok-1"}`))
		case "/download/artifact/art-tok-1":
			_, _ = w.Write([]byte(`{"room":{"room_id":"r1","room_total_users":"3"},"users":[{"user_id":"u1","name":"张三","is_admin":true}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewHTTPClient(srv.URL, "plugnmeet", "sec", 5*time.Second)
	ctx := context.Background()

	if err := c.EndRoom(ctx, "r1"); err != nil {
		t.Fatalf("EndRoom failed: %v", err)
	}
	if err := c.BroadcastToRoom(ctx, BroadcastToRoomReq{
		RoomID:          "r1",
		NotificationMsg: &BroadcastToRoomNotificationMsg{Text: "notice", Type: "NATS_SYSTEM_NOTIFICATION_INFO"},
	}); err != nil {
		t.Fatalf("BroadcastToRoom failed: %v", err)
	}
	past, err := c.FetchPastRooms(ctx, FetchPastRoomsReq{})
	if err != nil || int64(past.TotalRooms) != 2 || len(past.RoomsList) != 1 || int64(past.RoomsList[0].JoinedParticipants) != 5 {
		t.Fatalf("FetchPastRooms unexpected: %+v err=%v", past, err)
	}
	recs, err := c.FetchRecordings(ctx, FetchRecordingsReq{})
	if err != nil || int64(recs.TotalRecordings) != 1 || len(recs.RecordingsList) != 1 || int64(recs.RecordingsList[0].CreationTime) != 1765435200 {
		t.Fatalf("FetchRecordings unexpected: %+v err=%v", recs, err)
	}
	tok, err := c.GetRecordingDownloadToken(ctx, "rec-1")
	if err != nil || tok != "dl-abc" {
		t.Fatalf("GetRecordingDownloadToken unexpected: %q err=%v", tok, err)
	}
	if err := c.DeleteRecording(ctx, "rec-1"); err != nil {
		t.Fatalf("DeleteRecording failed: %v", err)
	}
	artTok, err := c.GetArtifactDownloadToken(ctx, "art-1")
	if err != nil || artTok != "art-tok-1" {
		t.Fatalf("GetArtifactDownloadToken unexpected: %q err=%v", artTok, err)
	}
	artBody, err := c.DownloadArtifact(ctx, artTok)
	if err != nil || len(artBody) == 0 {
		t.Fatalf("DownloadArtifact failed: %v", err)
	}
}
