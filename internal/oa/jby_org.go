package oa

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const (
	defaultJBYTxlcxPath       = "/pt-web/app/common/txlcx.service"
	defaultJBYGroupSearchPath = "/pt-web/app/common/group.service"
)

func (c *HTTPClient) queryJBYOrg(ctx context.Context, params OrgQueryParams) (*OrgQueryResult, error) {
	dynamicJGBH := strings.TrimSpace(params.JGBH)
	ptURL := strings.TrimSpace(params.PTURL)
	if strings.TrimSpace(params.Keyword) != "" {
		return c.queryJBYGroupSearch(ctx, strings.TrimSpace(params.Keyword), dynamicJGBH, ptURL)
	}
	effectiveJGBH := dynamicJGBH
	if effectiveJGBH == "" {
		effectiveJGBH = c.jby.JGBH
	}
	return c.queryJBYTxlcx(ctx, strings.TrimSpace(params.DeptID), effectiveJGBH, ptURL)
}

func (c *HTTPClient) resolveJBYEndpoint(configuredURL, defaultPath, overrideBase string) (string, error) {
	if strings.TrimSpace(overrideBase) == "" {
		return strings.TrimSpace(configuredURL), nil
	}
	base, err := NormalizeBaseURL(overrideBase, c.allowedHosts)
	if err != nil {
		return "", err
	}
	path := defaultPath
	if configuredURL != "" {
		if u, pErr := url.Parse(configuredURL); pErr == nil && u.Path != "" {
			path = u.Path
		}
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	// Avoid duplicating an application context prefix such as "/pt-web" when
	// pt_url already includes it (e.g. "http://host:port/pt-web").
	if baseU, bErr := url.Parse(base); bErr == nil {
		basePath := strings.TrimRight(baseU.Path, "/")
		if basePath != "" && (path == basePath || strings.HasPrefix(path, basePath+"/")) {
			return baseU.Scheme + "://" + baseU.Host + path, nil
		}
	}
	return base + path, nil
}

func (c *HTTPClient) queryJBYTxlcx(ctx context.Context, deptID, jgbh, ptURL string) (*OrgQueryResult, error) {
	targetURL, err := c.resolveJBYEndpoint(c.jby.TxlcxURL, defaultJBYTxlcxPath, ptURL)
	if err != nil {
		return nil, fmt.Errorf("resolve txlcx url: %w", err)
	}
	if targetURL == "" {
		return nil, errors.New("oa.jby.txlcx_url is not configured")
	}
	if deptID == "" {
		deptID = jgbh
	}

	reqBody := map[string]string{
		"jgbh":       jgbh,
		"deptid":     deptID,
		"deptids":    "",
		"roles":      "",
		"mainDeptid": "",
	}
	respBody, err := c.doJBYPost(ctx, targetURL, reqBody, jgbh)
	if err != nil {
		return nil, err
	}
	return parseJBYTxlcxResponse(respBody)
}

func (c *HTTPClient) queryJBYGroupSearch(ctx context.Context, keyword, dynamicJGBH, ptURL string) (*OrgQueryResult, error) {
	targetURL, err := c.resolveJBYEndpoint(c.jby.GroupSearchURL, defaultJBYGroupSearchPath, ptURL)
	if err != nil {
		return nil, fmt.Errorf("resolve group search url: %w", err)
	}
	if targetURL == "" {
		return nil, errors.New("oa.jby.group_search_url is not configured")
	}

	effectiveJGBH := c.jby.JGBH
	zxbm := c.jby.ZXBM
	deptIDs := c.jby.DefaultDeptIDs
	mainDeptID := c.jby.DefaultMainDeptID

	if dynamicJGBH != "" {
		// Dynamic jgbh from invite_hook_url always takes precedence over config.
		effectiveJGBH = dynamicJGBH
		zxbm = dynamicJGBH
		if dynamicJGBH != c.jby.JGBH {
			deptIDs = dynamicJGBH
			mainDeptID = dynamicJGBH
		}
	} else if zxbm == "" {
		zxbm = effectiveJGBH
	}

	reqBody := map[string]any{
		"robotBz":    true,
		"channel":    c.jby.Channel,
		"deptids":    deptIDs,
		"roles":      c.jby.DefaultRoles,
		"mainDeptid": mainDeptID,
		"userid":     c.jby.DefaultUserID,
		"ffbm":       c.jby.FFBM,
		"xingming":   keyword,
		"groupname":  keyword,
		"zxbm":       zxbm,
	}
	respBody, err := c.doJBYPost(ctx, targetURL, reqBody, effectiveJGBH)
	if err != nil {
		return nil, err
	}
	return parseJBYGroupSearchResponse(respBody)
}

func (c *HTTPClient) doJBYPost(ctx context.Context, targetURL string, payload any, jgbh string) ([]byte, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal jby request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("build jby request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if jgbh != "" {
		req.Header.Set("jgbh", jgbh)
	}
	if c.jby.Client != "" {
		req.Header.Set("client", c.jby.Client)
	}
	c.applyAuthHeader(req)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("call jby api: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, fmt.Errorf("read jby response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("jby api HTTP %d: %s", resp.StatusCode, string(body))
	}
	return unwrapDoubleEncodedJSON(body), nil
}

// unwrapDoubleEncodedJSON handles responses wrapped as a JSON string literal
// such as "{\"success\":true,...}".
func unwrapDoubleEncodedJSON(body []byte) []byte {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) >= 2 && trimmed[0] == '"' && trimmed[len(trimmed)-1] == '"' {
		var inner string
		if err := json.Unmarshal(trimmed, &inner); err == nil {
			return []byte(inner)
		}
	}
	return trimmed
}

type jbyTxlcxBody struct {
	Success *bool `json:"success"`
	Msg     string `json:"msg"`
	RYXX    []struct {
		RYSFBM string `json:"rysfbm"`
		RYSFMC string `json:"rysfmc"`
		RYXX   []struct {
			PersonID  string `json:"personid"`
			Xingming  string `json:"xingming"`
			ZBMMc     string `json:"zbmMc"`
			HeadPhoto string `json:"headphoto"`
		} `json:"ryxx"`
	} `json:"ryxx"`
	BMXX []struct {
		IDNew   string `json:"idNew"`
		BM      string `json:"bm"`
		MC      string `json:"mc"`
		UserNum int    `json:"usernum"`
	} `json:"bmxx"`
	JGXX []struct {
		JGBH    string `json:"jgbh"`
		IDNew   string `json:"idNew"`
		JGMC    string `json:"jgmc"`
		UserNum int    `json:"usernum"`
	} `json:"jgxx"`
	Data *jbyTxlcxBody `json:"data"`
}

func parseJBYTxlcxResponse(body []byte) (*OrgQueryResult, error) {
	var parsed jbyTxlcxBody
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode txlcx response: %w", err)
	}
	if parsed.Success != nil && !*parsed.Success {
		msg := strings.TrimSpace(parsed.Msg)
		if msg == "" {
			msg = "txlcx api returned success=false"
		}
		return nil, errors.New(msg)
	}

	// Support both direct internal response (top-level ryxx/bmxx/jgxx)
	// and gateway-wrapped response (data.ryxx/data.bmxx/data.jgxx).
	src := &parsed
	if len(parsed.RYXX) == 0 && len(parsed.BMXX) == 0 && len(parsed.JGXX) == 0 && parsed.Data != nil {
		src = parsed.Data
	}

	res := &OrgQueryResult{
		Departments: make([]Department, 0, len(src.JGXX)+len(src.BMXX)),
		Users:       make([]OrgUser, 0),
	}

	seenUsers := make(map[string]struct{})
	for _, group := range src.RYXX {
		for _, p := range group.RYXX {
			uid := strings.TrimSpace(p.PersonID)
			name := strings.TrimSpace(p.Xingming)
			if uid == "" || name == "" {
				continue
			}
			if _, dup := seenUsers[uid]; dup {
				continue
			}
			seenUsers[uid] = struct{}{}
			res.Users = append(res.Users, OrgUser{
				UserID:     uid,
				Name:       name,
				Department: strings.TrimSpace(p.ZBMMc),
				Avatar:     strings.TrimSpace(p.HeadPhoto),
			})
		}
	}

	for _, jg := range src.JGXX {
		deptID := strings.TrimSpace(jg.JGBH)
		if deptID == "" {
			deptID = strings.TrimSpace(jg.IDNew)
		}
		name := strings.TrimSpace(jg.JGMC)
		if deptID == "" || name == "" {
			continue
		}
		res.Departments = append(res.Departments, Department{
			DeptID:  deptID,
			Name:    name,
			Type:    "org",
			UserNum: jg.UserNum,
		})
	}

	for _, bm := range src.BMXX {
		deptID := strings.TrimSpace(bm.IDNew)
		if deptID == "" {
			deptID = strings.TrimSpace(bm.BM)
		}
		name := strings.TrimSpace(bm.MC)
		if deptID == "" || name == "" {
			continue
		}
		res.Departments = append(res.Departments, Department{
			DeptID:  deptID,
			Name:    name,
			Type:    "dept",
			UserNum: bm.UserNum,
		})
	}

	return res, nil
}

type jbyGroupSearchResp struct {
	Success *bool              `json:"success"`
	Msg     string             `json:"msg"`
	Data    [][]jbySearchEntry `json:"data"`
}

type jbySearchEntry struct {
	ID           int64  `json:"id"`
	UserID       int64  `json:"userid"`
	Xingming     string `json:"xingming"`
	DeptFullName string `json:"deptFullName"`
	ZBMMc        string `json:"zbmMc"`
	EJBM         string `json:"ejbm"`
	HeadPhoto    string `json:"headphoto"`
	FilePath     string `json:"filepath"`
}

func parseJBYGroupSearchResponse(body []byte) (*OrgQueryResult, error) {
	var parsed jbyGroupSearchResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("decode group search response: %w", err)
	}
	if parsed.Success != nil && !*parsed.Success {
		msg := strings.TrimSpace(parsed.Msg)
		if msg == "" {
			msg = "group search api returned success=false"
		}
		return nil, errors.New(msg)
	}

	res := &OrgQueryResult{
		Departments: []Department{},
		Users:       make([]OrgUser, 0),
	}
	if len(parsed.Data) == 0 {
		return res, nil
	}

	seen := make(map[string]struct{}, len(parsed.Data[0]))
	for _, entry := range parsed.Data[0] {
		numID := entry.UserID
		if numID == 0 {
			numID = entry.ID
		}
		name := strings.TrimSpace(entry.Xingming)
		if numID <= 0 || name == "" {
			continue
		}
		uid := strconv.FormatInt(numID, 10)
		if _, dup := seen[uid]; dup {
			continue
		}
		seen[uid] = struct{}{}

		dept := strings.TrimSpace(entry.DeptFullName)
		if dept == "" {
			dept = strings.TrimSpace(entry.ZBMMc)
		}
		if dept == "" {
			dept = strings.TrimSpace(entry.EJBM)
		}

		avatar := strings.TrimSpace(entry.HeadPhoto)
		if avatar == "" {
			avatar = strings.TrimSpace(entry.FilePath)
		}

		res.Users = append(res.Users, OrgUser{
			UserID:     uid,
			Name:       name,
			Department: dept,
			Avatar:     avatar,
		})
	}
	return res, nil
}
