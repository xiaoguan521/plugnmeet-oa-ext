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
