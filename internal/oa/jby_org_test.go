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

func TestExtractHookURLParams_EncodedPTURL(t *testing.T) {
	// URL-encoded host:port
	p, err := ExtractHookURLParams("http://oa.example.com/push.service?jgbh=2000000002&pt_url=192.0.2.10%3A3203&keep=1", nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if p.CleanURL != "http://oa.example.com/push.service?keep=1" || p.JGBH != "2000000002" || p.PTURL != "http://192.0.2.10:3203" {
		t.Fatalf("unexpected params: %+v", p)
	}

	// URL-encoded full https URL with trailing slash
	p2, err := ExtractHookURLParams("http://oa.example.com/push.service?pt_url=https%3A%2F%2Foa.example.com%3A8443%2F", []string{"oa.example.com"})
	if err != nil {
		t.Fatalf("unexpected err for https pt_url: %v", err)
	}
	if p2.CleanURL != "http://oa.example.com/push.service" || p2.PTURL != "https://oa.example.com:8443" {
		t.Fatalf("unexpected https params: %+v", p2)
	}

	// Disallowed host rejected by allowlist
	if _, err := ExtractHookURLParams("http://oa.example.com/push.service?pt_url=evil.example.com%3A80", []string{"oa.example.com"}); err == nil {
		t.Fatal("expected disallowed pt_url host rejected")
	}
}

func TestJBYOrgClient_DynamicPTURLOverride(t *testing.T) {
	var hitPaths []string
	dynSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitPaths = append(hitPaths, r.URL.Path)
		switch r.URL.Path {
		case "/pt-web/app/common/txlcx.service":
			_, _ = w.Write([]byte(`{"success":true,"ryxx":[{"ryxx":[{"personid":"200000088","xingming":"赵六","zbmMc":"测试部"}]}],"bmxx":[],"jgxx":[]}`))
		case "/pt-web/app/common/group.service":
			_, _ = w.Write([]byte(`{"success":true,"data":[[{"userid":200000088,"xingming":"赵六","deptFullName":"测试部"}],[]]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer dynSrv.Close()

	// Configured URLs point to an unreachable port; dynamic PTURL must override them.
	client := NewHTTPClient("", nil, "", "", 5*time.Second, false).WithJBYOrg(JBYOptions{
		TxlcxURL:       "http://127.0.0.1:1/pt-web/app/common/txlcx.service",
		GroupSearchURL: "http://127.0.0.1:1/pt-web/app/common/group.service",
		JGBH:           "1000000001",
		Client:         "4",
	})

	// Pass host:port without scheme to mimic ?pt_url=127.0.0.1:xxxxx
	hostPort := dynSrv.Listener.Addr().String()
	res1, err := client.QueryOrg(context.Background(), OrgQueryParams{JGBH: "2000000002", PTURL: hostPort})
	if err != nil {
		t.Fatalf("dynamic pt_url txlcx failed: %v", err)
	}
	if len(res1.Users) != 1 || res1.Users[0].UserID != "200000088" {
		t.Fatalf("unexpected txlcx users: %+v", res1.Users)
	}

	res2, err := client.QueryOrg(context.Background(), OrgQueryParams{Keyword: "赵", JGBH: "2000000002", PTURL: hostPort})
	if err != nil {
		t.Fatalf("dynamic pt_url group search failed: %v", err)
	}
	if len(res2.Users) != 1 || res2.Users[0].UserID != "200000088" {
		t.Fatalf("unexpected group users: %+v", res2.Users)
	}
	if len(hitPaths) != 2 || hitPaths[0] != "/pt-web/app/common/txlcx.service" || hitPaths[1] != "/pt-web/app/common/group.service" {
		t.Fatalf("unexpected hit paths: %+v", hitPaths)
	}

	// pt_url already carrying "/pt-web" prefix must not duplicate "/pt-web/pt-web/..."
	hitPaths = nil
	if _, err := client.QueryOrg(context.Background(), OrgQueryParams{JGBH: "2000000002", PTURL: "http://" + hostPort + "/pt-web"}); err != nil {
		t.Fatalf("pt_url with /pt-web prefix failed: %v", err)
	}
	if len(hitPaths) != 1 || hitPaths[0] != "/pt-web/app/common/txlcx.service" {
		t.Fatalf("expected deduplicated path, got: %+v", hitPaths)
	}
}

func TestExtractHookURLParams_CaseInsensitiveAndDynamicZXBMPriority(t *testing.T) {
	// Case-insensitive query keys JGBH / PT_URL and camelCase ptUrl (raw host:port)
	p, err := ExtractHookURLParams("http://oa.example.com/push.service?JGBH=1000000001&PT_URL=192.0.2.10%3A3203", nil)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if p.CleanURL != "http://oa.example.com/push.service" || p.JGBH != "1000000001" || p.PTURL != "http://192.0.2.10:3203" {
		t.Fatalf("case-insensitive extract failed: %+v", p)
	}

	pCamel, err := ExtractHookURLParams("http://oa.example.com/push.service?jgbh=1000000002&ptUrl=192.168.1.1:8888", nil)
	if err != nil {
		t.Fatalf("unexpected err for ptUrl: %v", err)
	}
	if pCamel.CleanURL != "http://oa.example.com/push.service" || pCamel.JGBH != "1000000002" || pCamel.PTURL != "http://192.168.1.1:8888" {
		t.Fatalf("camelCase ptUrl extract failed: %+v", pCamel)
	}

	// Even when dynamic jgbh equals configured jgbh while configured zxbm differs,
	// dynamic jgbh must override zxbm.
	var gotZXBM string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		gotZXBM, _ = body["zxbm"].(string)
		_, _ = w.Write([]byte(`{"success":true,"data":[[],[]]}`))
	}))
	defer srv.Close()

	client := NewHTTPClient("", nil, "", "", 5*time.Second, false).WithJBYOrg(JBYOptions{
		GroupSearchURL: srv.URL + "/group",
		JGBH:           "1000000001",
		ZXBM:           "9999999999",
		Client:         "4",
	})
	if _, err := client.QueryOrg(context.Background(), OrgQueryParams{Keyword: "张", JGBH: "1000000001"}); err != nil {
		t.Fatalf("group search failed: %v", err)
	}
	if gotZXBM != "1000000001" {
		t.Fatalf("expected dynamic jgbh to take precedence for zxbm, got %q", gotZXBM)
	}
}
