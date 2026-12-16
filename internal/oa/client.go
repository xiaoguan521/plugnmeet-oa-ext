package oa

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client interface {
	QueryOrg(ctx context.Context, params OrgQueryParams) (*OrgQueryResult, error)
	SendInviteHook(ctx context.Context, hookURL string, payload InviteHookPayload) error
	SendJBYPushRemind(ctx context.Context, pushURL string, payload JBYPushRemindPayload) (string, error)
}

type JBYPushRemindPayload struct {
	SendContent string `json:"sendContent"`
	SendTo      string `json:"sendTo"`
	SendTitle   string `json:"sendTitle"`
	SendType    string `json:"sendType"`
	SendUsers   string `json:"sendUsers"`
	SendZXBM    string `json:"sendZxbm"`
}

type OrgQueryParams struct {
	OperatorUserID string
	DeptID         string
	Keyword        string
	JGBH           string
	PTURL          string
}

type Department struct {
	DeptID   string `json:"dept_id"`
	Name     string `json:"name"`
	ParentID string `json:"parent_id,omitempty"`
	Type     string `json:"type,omitempty"`
	UserNum  int    `json:"user_num,omitempty"`
}

type OrgUser struct {
	UserID     string `json:"user_id"`
	Name       string `json:"name"`
	Department string `json:"department,omitempty"`
	Avatar     string `json:"avatar,omitempty"`
	InRoom     bool   `json:"in_room"`
}

type OrgQueryResult struct {
	Departments []Department `json:"departments"`
	Users       []OrgUser    `json:"users"`
}

type InviterInfo struct {
	UserID   string `json:"user_id"`
	ExUserID string `json:"ex_user_id,omitempty"`
	Name     string `json:"name"`
}

type InviteeInfo struct {
	UserID     string `json:"user_id"`
	Name       string `json:"name"`
	Department string `json:"department,omitempty"`
	Avatar     string `json:"avatar,omitempty"`
}

type InviteHookPayload struct {
	RoomID      string        `json:"room_id"`
	RoomSID     string        `json:"room_sid,omitempty"`
	OAMeetingID string        `json:"oa_meeting_id,omitempty"`
	RoomTitle   string        `json:"room_title,omitempty"`
	Inviter     InviterInfo   `json:"inviter"`
	Invitees    []InviteeInfo `json:"invitees"`
	InvitedAt   int64         `json:"invited_at"`
}

type JBYOptions struct {
	TxlcxURL          string
	GroupSearchURL    string
	JGBH              string
	ZXBM              string
	Client            string
	Channel           string
	FFBM              string
	DefaultDeptIDs    string
	DefaultRoles      string
	DefaultMainDeptID string
	DefaultUserID     int64
}

type HTTPClient struct {
	orgMode         string
	orgAPIURL       string
	jby             JBYOptions
	allowedHosts    []string
	authHeaderName  string
	authHeaderValue string
	httpClient      *http.Client
}

func NewHTTPClient(orgAPIURL string, allowedHosts []string, authHeaderName, authHeaderValue string, timeout time.Duration, insecureSkipVerify bool) *HTTPClient {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if insecureSkipVerify {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // controlled via explicit config for internal self-signed certs
	}
	return &HTTPClient{
		orgMode:         "generic",
		orgAPIURL:       strings.TrimSpace(orgAPIURL),
		allowedHosts:    allowedHosts,
		authHeaderName:  strings.TrimSpace(authHeaderName),
		authHeaderValue: authHeaderValue,
		httpClient: &http.Client{
			Timeout:   timeout,
			Transport: tr,
		},
	}
}

func (c *HTTPClient) WithJBYOrg(opts JBYOptions) *HTTPClient {
	c.orgMode = "jby"
	opts.TxlcxURL = strings.TrimSpace(opts.TxlcxURL)
	opts.GroupSearchURL = strings.TrimSpace(opts.GroupSearchURL)
	opts.JGBH = strings.TrimSpace(opts.JGBH)
	opts.ZXBM = strings.TrimSpace(opts.ZXBM)
	if opts.ZXBM == "" {
		opts.ZXBM = opts.JGBH
	}
	if opts.Client == "" {
		opts.Client = "4"
	}
	c.jby = opts
	return c
}

// ValidateHookURL enforces http/https and optional host allowlist to prevent SSRF.
func ValidateHookURL(rawURL string, allowedHosts []string) error {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return errors.New("hook url is empty")
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid hook url: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return errors.New("hook url scheme must be http or https")
	}
	if u.Hostname() == "" {
		return errors.New("hook url host is empty")
	}
	if len(allowedHosts) == 0 {
		return nil
	}
	hostLower := strings.ToLower(u.Host)
	hostnameLower := strings.ToLower(u.Hostname())
	for _, allowed := range allowedHosts {
		a := strings.ToLower(strings.TrimSpace(allowed))
		if a == "" {
			continue
		}
		if a == hostLower || a == hostnameLower {
			return nil
		}
	}
	return fmt.Errorf("hook host %q is not in allowed_hook_hosts", u.Host)
}

// HookURLParams holds optional dynamic parameters extracted from invite_hook_url.
type HookURLParams struct {
	CleanURL string
	JGBH     string
	PTURL    string
}

// ExtractHookURLParams extracts optional "jgbh" and "pt_url" query parameters
// (automatically URL-decoded by net/url) from invite_hook_url, validates and
// normalizes pt_url, and returns the URL with those two parameters stripped.
func ExtractHookURLParams(rawURL string, allowedHosts []string) (*HookURLParams, error) {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return &HookURLParams{}, nil
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("invalid invite_hook_url: %w", err)
	}
	q := u.Query()
	var jgbh, rawPTURL string
	for k, vals := range q {
		switch {
		case strings.EqualFold(k, "jgbh"):
			if jgbh == "" && len(vals) > 0 {
				jgbh = strings.TrimSpace(vals[0])
			}
			q.Del(k)
		case strings.EqualFold(k, "pt_url") || strings.EqualFold(k, "pturl"):
			if rawPTURL == "" && len(vals) > 0 {
				rawPTURL = strings.TrimSpace(vals[0])
			}
			q.Del(k)
		}
	}
	u.RawQuery = q.Encode()

	normalizedPTURL := ""
	if rawPTURL != "" {
		normalizedPTURL, err = NormalizeBaseURL(rawPTURL, allowedHosts)
		if err != nil {
			return nil, fmt.Errorf("invalid pt_url: %w", err)
		}
	}

	return &HookURLParams{
		CleanURL: u.String(),
		JGBH:     jgbh,
		PTURL:    normalizedPTURL,
	}, nil
}

// NormalizeBaseURL normalizes a host:port or full http(s):// URL into a clean
// base URL without trailing slash, and checks it against allowedHosts.
func NormalizeBaseURL(raw string, allowedHosts []string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	if err := ValidateHookURL(s, allowedHosts); err != nil {
		return "", err
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", err
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.Path = strings.TrimRight(u.Path, "/")
	return strings.TrimRight(u.String(), "/"), nil
}

// ExtractJGBHFromHookURL is kept as a convenience helper for callers that only need jgbh.
func ExtractJGBHFromHookURL(rawURL string) (cleanURL string, jgbh string, err error) {
	p, err := ExtractHookURLParams(rawURL, nil)
	if err != nil {
		return "", "", err
	}
	return p.CleanURL, p.JGBH, nil
}

func (c *HTTPClient) QueryOrg(ctx context.Context, params OrgQueryParams) (*OrgQueryResult, error) {
	if c.orgMode == "jby" {
		return c.queryJBYOrg(ctx, params)
	}
	return c.queryGenericOrg(ctx, params)
}

func (c *HTTPClient) queryGenericOrg(ctx context.Context, params OrgQueryParams) (*OrgQueryResult, error) {
	if c.orgAPIURL == "" {
		return nil, errors.New("oa.org_api_url is not configured")
	}
	u, err := url.Parse(c.orgAPIURL)
	if err != nil {
		return nil, fmt.Errorf("invalid oa.org_api_url: %w", err)
	}
	q := u.Query()
	if params.OperatorUserID != "" {
		q.Set("operator_user_id", params.OperatorUserID)
	}
	if params.DeptID != "" {
		q.Set("dept_id", params.DeptID)
	}
	if params.Keyword != "" {
		q.Set("keyword", params.Keyword)
	}
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("build oa org request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	c.applyAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call oa org api: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read oa org response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("oa org api HTTP %d: %s", resp.StatusCode, string(body))
	}

	return parseOrgResponse(body)
}

func (c *HTTPClient) SendInviteHook(ctx context.Context, hookURL string, payload InviteHookPayload) error {
	if err := ValidateHookURL(hookURL, c.allowedHosts); err != nil {
		return err
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal invite hook payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, hookURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build invite hook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	c.applyAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("call oa invite hook: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read oa invite hook response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("oa invite hook HTTP %d: %s", resp.StatusCode, string(respBody))
	}

	// If OA returns JSON with explicit status:false or success:false, surface the error message.
	var check struct {
		Status  *bool  `json:"status"`
		Success *bool  `json:"success"`
		Msg     string `json:"msg"`
	}
	if len(respBody) > 0 && json.Unmarshal(respBody, &check) == nil {
		if (check.Status != nil && !*check.Status) || (check.Success != nil && !*check.Success) {
			if check.Msg != "" {
				return fmt.Errorf("oa invite hook rejected: %s", check.Msg)
			}
			return errors.New("oa invite hook returned failure status")
		}
	}

	return nil
}

// SendJBYPushRemind sends a single-user reminder message with a direct join link
// to pushRemindsByUserid.service and returns the raw response body for logging.
func (c *HTTPClient) SendJBYPushRemind(ctx context.Context, pushURL string, payload JBYPushRemindPayload) (string, error) {
	if err := ValidateHookURL(pushURL, c.allowedHosts); err != nil {
		return "", err
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("marshal jby push payload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, pushURL, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("build jby push request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	c.applyAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("call jby push remind: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("read jby push response: %w", err)
	}
	respText := strings.TrimSpace(string(respBody))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return respText, fmt.Errorf("jby push remind HTTP %d: %s", resp.StatusCode, respText)
	}

	unwrapped := unwrapDoubleEncodedJSON(respBody)
	var check struct {
		Status  *bool  `json:"status"`
		Success *bool  `json:"success"`
		Msg     string `json:"msg"`
	}
	if len(unwrapped) > 0 && json.Unmarshal(unwrapped, &check) == nil {
		if (check.Status != nil && !*check.Status) || (check.Success != nil && !*check.Success) {
			if check.Msg != "" {
				return respText, fmt.Errorf("jby push remind rejected: %s", check.Msg)
			}
			return respText, errors.New("jby push remind returned failure status")
		}
	}

	return respText, nil
}

func (c *HTTPClient) applyAuthHeader(req *http.Request) {
	if c.authHeaderName != "" && c.authHeaderValue != "" {
		req.Header.Set(c.authHeaderName, c.authHeaderValue)
	}
}

// parseOrgResponse tolerates common OA JSON wrappers:
// { "users": [...], "departments": [...] }
// { "data": { "users": [...], "departments": [...] } }
// { "data": [...] } or { "list": [...] }
func parseOrgResponse(body []byte) (*OrgQueryResult, error) {
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("decode oa org json: %w", err)
	}
	if st, ok := raw["status"].(bool); ok && !st {
		msg, _ := raw["msg"].(string)
		if msg == "" {
			msg = "oa org api returned status=false"
		}
		return nil, errors.New(msg)
	}

	res := &OrgQueryResult{
		Departments: []Department{},
		Users:       []OrgUser{},
	}

	container := raw
	if dataObj, ok := raw["data"].(map[string]any); ok {
		container = dataObj
	}

	// Extract departments if present.
	if rawDepts, ok := container["departments"].([]any); ok {
		for _, item := range rawDepts {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			deptID := firstString(m, "dept_id", "deptId", "id")
			name := firstString(m, "name", "dept_name", "deptName")
			if deptID == "" || name == "" {
				continue
			}
			res.Departments = append(res.Departments, Department{
				DeptID:   deptID,
				Name:     name,
				ParentID: firstString(m, "parent_id", "parentId"),
			})
		}
	}

	// Extract users from container["users"], raw["data"] (array), or container["list"].
	var rawUsers []any
	if u, ok := container["users"].([]any); ok {
		rawUsers = u
	} else if d, ok := raw["data"].([]any); ok {
		rawUsers = d
	} else if l, ok := container["list"].([]any); ok {
		rawUsers = l
	}

	for _, item := range rawUsers {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		userID := firstString(m, "user_id", "userId", "id")
		name := firstString(m, "name", "user_name", "userName")
		if userID == "" || name == "" {
			continue
		}
		res.Users = append(res.Users, OrgUser{
			UserID:     userID,
			Name:       name,
			Department: firstString(m, "department", "dept_name", "deptName"),
			Avatar:     firstString(m, "avatar", "profile_pic", "profilePic"),
		})
	}

	return res, nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
	}
	return ""
}
