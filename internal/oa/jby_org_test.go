package oa

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestJBYOrgClient_TxlcxAndGroupSearch(t *testing.T) {
	var lastTxlcxBody map[string]any
	var lastSearchHeaders http.Header
	var lastSearchBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/txlcx":
			_ = json.NewDecoder(r.Body).Decode(&lastTxlcxBody)
			// Direct internal response without outer "data" wrapper
			_, _ = w.Write([]byte(`{
				"success": true,
				"ryxx": [
					{
						"rysfbm": "01",
						"rysfmc": "高管",
						"ryxx": [
							{"personid": "200000001", "xingming": "张三", "zbmMc": "执委会", "headphoto": "https://img.example.com/1.jpg "}
						]
					},
					{
						"rysfbm": "03",
						"rysfmc": "组织",
						"ryxx": [
							{"personid": "200000001", "xingming": "张三", "zbmMc": "执委会", "headphoto": ""},
							{"personid": "200000002", "xingming": "李四", "zbmMc": "研发部", "headphoto": " "}
						]
					}
				],
				"bmxx": [
					{"idNew": "100000000118", "bm": "100000000118", "mc": "工会委员会", "usernum": 21}
				],
				"jgxx": [
					{"jgbh": "100000000101", "idNew": "100000000101", "jgmc": "测试科技有限公司", "usernum": 570}
				]
			}`))
		case "/group":
			lastSearchHeaders = r.Header.Clone()
			_ = json.NewDecoder(r.Body).Decode(&lastSearchBody)
			_, _ = w.Write([]byte(`{
				"success": true,
				"msg": "获取成功",
				"data": [
					[
						{
							"id": 200000010,
							"userid": 200000010,
							"xingming": "王五",
							"deptFullName": "测试科技有限公司/研发中心/后端组",
							"zbmMc": "后端组",
							"filepath": "https://img.example.com/10.png"
						}
					],
					[],
					[]
				]
			}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewHTTPClient("", nil, "", "", 5*time.Second, false).WithJBYOrg(JBYOptions{
		TxlcxURL:          srv.URL + "/txlcx",
		GroupSearchURL:    srv.URL + "/group",
		JGBH:              "1000000001",
		ZXBM:              "1000000001",
		Client:            "4",
		Channel:           "zmd",
		FFBM:              "14",
		DefaultDeptIDs:    "10000000010101",
		DefaultRoles:      "100,200",
		DefaultMainDeptID: "10000000010101",
		DefaultUserID:     200000099,
	})

	// 1. Empty keyword -> txlcx.service (uses personid)
	treeRes, err := client.QueryOrg(context.Background(), OrgQueryParams{})
	if err != nil {
		t.Fatalf("txlcx query failed: %v", err)
	}
	if lastTxlcxBody["deptid"] != "1000000001" {
		t.Fatalf("expected root jgbh as default deptid, got %v", lastTxlcxBody["deptid"])
	}
	if len(treeRes.Users) != 2 {
		t.Fatalf("expected 2 deduplicated users, got %+v", treeRes.Users)
	}
	if treeRes.Users[0].UserID != "200000001" || treeRes.Users[0].Name != "张三" || treeRes.Users[0].Avatar != "https://img.example.com/1.jpg" {
		t.Fatalf("unexpected first user: %+v", treeRes.Users[0])
	}
	if len(treeRes.Departments) != 2 || treeRes.Departments[0].DeptID != "100000000101" || treeRes.Departments[0].Type != "org" {
		t.Fatalf("unexpected departments: %+v", treeRes.Departments)
	}

	// 2. Non-empty keyword -> group.service (uses userid + jgbh/client headers)
	searchRes, err := client.QueryOrg(context.Background(), OrgQueryParams{Keyword: "王"})
	if err != nil {
		t.Fatalf("group search failed: %v", err)
	}
	if lastSearchHeaders.Get("jgbh") != "1000000001" || lastSearchHeaders.Get("client") != "4" {
		t.Fatalf("missing required jgbh/client headers: %v", lastSearchHeaders)
	}
	if lastSearchBody["xingming"] != "王" || lastSearchBody["groupname"] != "王" {
		t.Fatalf("unexpected search body: %+v", lastSearchBody)
	}
	if len(searchRes.Users) != 1 || searchRes.Users[0].UserID != "200000010" || searchRes.Users[0].Department != "测试科技有限公司/研发中心/后端组" {
		t.Fatalf("unexpected search users: %+v", searchRes.Users)
	}
}

func TestUnwrapDoubleEncodedJSON(t *testing.T) {
	raw := []byte(`"{\"success\":true,\"data\":[[],[]]}"`)
	unwrapped := unwrapDoubleEncodedJSON(raw)
	res, err := parseJBYGroupSearchResponse(unwrapped)
	if err != nil {
		t.Fatalf("parse unwrapped double-encoded json failed: %v", err)
	}
	if len(res.Users) != 0 {
		t.Fatalf("expected empty users, got %d", len(res.Users))
	}
}

func TestExtractJGBHFromHookURL(t *testing.T) {
	clean, jgbh, err := ExtractJGBHFromHookURL("http://oa.example.com/push.service?jgbh=2000000002")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if clean != "http://oa.example.com/push.service" || jgbh != "2000000002" {
		t.Fatalf("got clean=%q jgbh=%q", clean, jgbh)
	}

	clean, jgbh, err = ExtractJGBHFromHookURL("http://oa.example.com/push.service?foo=1&jgbh=2000000002&bar=2")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if clean != "http://oa.example.com/push.service?bar=2&foo=1" || jgbh != "2000000002" {
		t.Fatalf("got clean=%q jgbh=%q", clean, jgbh)
	}

	clean, jgbh, err = ExtractJGBHFromHookURL("http://oa.example.com/push.service")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if clean != "http://oa.example.com/push.service" || jgbh != "" {
		t.Fatalf("got clean=%q jgbh=%q", clean, jgbh)
	}
}

func TestJBYOrgClient_DynamicJGBHOverride(t *testing.T) {
	var txlcxHeaderJGBH string
	var txlcxBody map[string]any
	var searchHeaderJGBH string
	var searchBody map[string]any

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/txlcx":
			txlcxHeaderJGBH = r.Header.Get("jgbh")
			_ = json.NewDecoder(r.Body).Decode(&txlcxBody)
			_, _ = w.Write([]byte(`{"success":true,"ryxx":[],"bmxx":[],"jgxx":[]}`))
		case "/group":
			searchHeaderJGBH = r.Header.Get("jgbh")
			_ = json.NewDecoder(r.Body).Decode(&searchBody)
			_, _ = w.Write([]byte(`{"success":true,"data":[[],[]]}`))
		}
	}))
	defer srv.Close()

	client := NewHTTPClient("", nil, "", "", 5*time.Second, false).WithJBYOrg(JBYOptions{
		TxlcxURL:          srv.URL + "/txlcx",
		GroupSearchURL:    srv.URL + "/group",
		JGBH:              "1000000001",
		ZXBM:              "1000000001",
		Client:            "4",
		Channel:           "zmd",
		FFBM:              "14",
		DefaultDeptIDs:    "10000000010101",
		DefaultRoles:      "100,200",
		DefaultMainDeptID: "10000000010101",
		DefaultUserID:     200000099,
	})

	// Dynamic jgbh different from configured default
	if _, err := client.QueryOrg(context.Background(), OrgQueryParams{JGBH: "2000000002"}); err != nil {
		t.Fatalf("dynamic txlcx failed: %v", err)
	}
	if txlcxHeaderJGBH != "2000000002" || txlcxBody["jgbh"] != "2000000002" || txlcxBody["deptid"] != "2000000002" {
		t.Fatalf("txlcx did not apply dynamic jgbh: hdr=%q body=%+v", txlcxHeaderJGBH, txlcxBody)
	}

	if _, err := client.QueryOrg(context.Background(), OrgQueryParams{Keyword: "张", JGBH: "2000000002"}); err != nil {
		t.Fatalf("dynamic group search failed: %v", err)
	}
	if searchHeaderJGBH != "2000000002" || searchBody["zxbm"] != "2000000002" ||
		searchBody["deptids"] != "2000000002" || searchBody["mainDeptid"] != "2000000002" {
		t.Fatalf("group search did not apply dynamic jgbh: hdr=%q body=%+v", searchHeaderJGBH, searchBody)
	}
}
