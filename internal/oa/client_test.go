package oa

import "testing"

func TestValidateHookURL(t *testing.T) {
	allowed := []string{"oa.internal", "192.0.2.10:8080"}

	if err := ValidateHookURL("https://oa.internal/api/notify", allowed); err != nil {
		t.Fatalf("expected allowed host, got: %v", err)
	}
	if err := ValidateHookURL("http://192.0.2.10:8080/hook", allowed); err != nil {
		t.Fatalf("expected allowed host:port, got: %v", err)
	}
	if err := ValidateHookURL("https://evil.com/hook", allowed); err == nil {
		t.Fatal("expected disallowed host rejected")
	}
	if err := ValidateHookURL("file:///etc/passwd", allowed); err == nil {
		t.Fatal("expected non-http scheme rejected")
	}
}

func TestParseOrgResponseVariants(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantUsers int
		wantDepts int
	}{
		{
			name:      "top-level users and departments",
			body:      `{"status":true,"departments":[{"dept_id":"d1","name":"信息中心"}],"users":[{"user_id":"u1","name":"张三","department":"信息中心"}]}`,
			wantUsers: 1,
			wantDepts: 1,
		},
		{
			name:      "nested data object with camelCase fields",
			body:      `{"code":0,"data":{"departments":[{"deptId":"d2","deptName":"综合办"}],"users":[{"userId":"u2","userName":"李四","deptName":"综合办"}]}}`,
			wantUsers: 1,
			wantDepts: 1,
		},
		{
			name:      "data array directly",
			body:      `{"status":true,"data":[{"user_id":"u3","name":"王五"}]}`,
			wantUsers: 1,
			wantDepts: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := parseOrgResponse([]byte(tc.body))
			if err != nil {
				t.Fatalf("parse failed: %v", err)
			}
			if len(res.Users) != tc.wantUsers || len(res.Departments) != tc.wantDepts {
				t.Fatalf("got users=%d depts=%d, want %d/%d", len(res.Users), len(res.Departments), tc.wantUsers, tc.wantDepts)
			}
		})
	}
}
