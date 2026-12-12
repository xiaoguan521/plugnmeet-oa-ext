# OA 即时建会与会中邀请扩展接口补充文档

> **适用对象**：OA 后端开发人员  
> **定位**：精简速查版，仅包含「即时建会 + 会中邀请参会者 + 被邀请人点击通知入会」所需的 **4 个接口**。录制、考勤、全部原生 Webhook 请参考主文档 `plugnmeet-OA-API.md`。

---

## 1. 一图看懂完整对接流程

```mermaid
sequenceDiagram
    participant OAFE as OA 前端 / 参会人浏览器
    participant OABE as OA 后端
    participant EXT as 会议扩展服务 (Nginx 443 /ext/*)
    participant PNM as plugNMeet (Nginx 443 /auth/*)

    Note over OAFE,PNM: ① 即时建会 + 发起人进会
    OAFE->>OABE: 点击“发起会议”
    OABE->>EXT: POST /ext/oa/meeting/create (带建会参数 + 发起人 + invite_hook_url)
    EXT-->>OABE: 返回 room_id、access_token、join_url
    OABE-->>OAFE: 打开 join_url 直接进入会场

    Note over OAFE,OABE: ② 会中选人邀请（会内所有参会人均可操作）
    OAFE->>EXT: 会场内点击“邀请参会者”
    EXT->>OABE: GET {org_api_url}?operator_user_id=&dept_id=&keyword=
    OABE-->>EXT: 返回组织/人员列表（会场自动置灰已在会人员）
    OAFE->>EXT: 勾选参会人，点击“发送邀请”
    EXT->>OABE: POST {invite_hook_url} (仅传房间与被邀请人名单，不传 token)
    OABE-->>OABE: 发送 OA 通知（附 OA 自己的入会中转链接）

    Note over OAFE,PNM: ③ 被邀请人点击通知入会（现取现发）
    OAFE->>OABE: 点击 OA 通知里的入会链接（带 room_id）
    OABE->>OABE: 校验 OA 登录态
    OABE->>PNM: POST /auth/room/getJoinToken (现场签发 10 分钟有效 token)
    PNM-->>OABE: 返回 access_token
    OABE-->>OAFE: 跳转 https://{会议地址}/?access_token={token}
```

---

## 2. 接入地址与统一鉴权

- **统一入口**：Nginx **443 端口**（`https://<会议域名或IP>`）。内网测试阶段使用自签证书，OA 后端 HTTP 客户端需导入信任该证书。
- **签名规则**（`/ext/oa/*` 与 `/auth/*` **完全一致**）：
  - 方法：`POST`，`Content-Type: application/json`
  - 请求头：
    - `API-KEY: <分配的 api_key>`
    - `HASH-SIGNATURE: <小写十六进制 HMAC-SHA256(secret, 原始JSON请求体字节流)>`

```bash
# 签名计算参考（确保签名的 BODY 与实际发送的字节流完全一致）
SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')
```

> **安全红线**：`api_key` 与 `secret` 仅存放在 OA 后端，严禁下发至浏览器。

---

## 3. OA 后端调用我方的 2 个接口

### 3.1 即时建会（一步拿发起人入会链接）

- **地址**：`POST https://<会议地址>/ext/oa/meeting/create`
- **鉴权**：`API-KEY` + `HASH-SIGNATURE`
- **特性**：内部自动关闭等候室、开启考勤、绑定本场 `invite_hook_url`（Redis 保存 24h），并签发发起人（`is_admin: true`）入会 token。

**请求参数**：

| 字段名 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `room_id` | `string` | 是 | 房间唯一 ID，仅允许 `^[a-zA-Z0-9-_]+$` |
| `oa_meeting_id` | `string` | 否 | OA 会议主键（会在 `4.2` 邀请回调中原样回传） |
| `room_title` | `string` | 是 | 会议标题 |
| `room_type` | `string` | 否 | `meeting`（默认，互动会）或 `live`（讲座式：仅主持人开视频，参会人默认静音并锁定共享/白板） |
| `empty_timeout` | `uint32` | 否 | 无人时自动关闭秒数（默认 `1800`） |
| `max_participants` | `uint32` | 否 | 最大人数（`0` 或不传表示不限） |
| `room_duration` | `uint64` | 否 | 最长时长（分钟） |
| `enable_cloud_recording` | `bool` | 否 | 允许云录制（默认 `false`） |
| `auto_cloud_recording` | `bool` | 否 | 进房自动云录制（默认 `false`） |
| `webhook_url` | `string` | 否 | **原生房间/录制事件**回调地址（见主文档第 3 章） |
| `invite_hook_url` | `string` | 否 | **会中邀请通知**回调地址（不传用默认配置；Host 须在白名单内）。**支持在末尾追加 `?jgbh=<机构编号>&ptUrl=<平台地址>`**（同时兼容 `ptUrl` 与 `pt_url`，支持直接传 `ip:port` 或 URL 编码值，如 `http://.../pushRemindsByUserid.service?jgbh=1000000001&ptUrl=192.168.1.1:8888`）：`jgbh` 自动用于本场会议的通讯录、模糊搜索与邀请通知推送；`ptUrl` 自动替换本场会议调用通讯录与模糊搜索接口的 IP/端口（保留原路径）；两个参数在回调推送接口时会自动剥离，未传项均由服务端配置兜底 |
| `logout_url` | `string` | 否 | 退会后跳转地址 |
| `host.user_id` | `string` | 是 | 发起人唯一 ID（`^[a-zA-Z0-9-_]+$`） |
| `host.ex_user_id` | `string` | 否 | 发起人 OA 工号（不传默认等于 `host.user_id`） |
| `host.name` | `string` | 是 | 发起人姓名 |
| `host.profile_pic` | `string` | 否 | 发起人头像 URL |

> **两个 Hook 请勿混用**：`webhook_url` 收原生房间/录制事件；`invite_hook_url` 收会中邀请名单，数据结构不同，请使用不同路由接收。

**请求示例**：
```json
{
  "room_id": "oa-mtg-20261211-001",
  "oa_meeting_id": "MTG_99812",
  "room_title": "项目紧急评审会",
  "room_type": "meeting",
  "webhook_url": "https://<oa-host>/api/plugnmeet/events",
  "invite_hook_url": "https://<oa-host>/api/plugnmeet/invite-notify",
  "host": {
    "user_id": "emp_1001",
    "name": "张三"
  }
}
```

**成功响应（HTTP 200）**：
```json
{
  "status": true,
  "msg": "success",
  "data": {
    "room_id": "oa-mtg-20261211-001",
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "access_token": "eyJhbGciOiJIUzI1NiIs...",
    "join_url": "https://<会议地址>/?access_token=eyJhbGciOiJIUzI1NiIs..."
  }
}
```

**常见错误与业务拦截**：
- `HTTP 401`：签名无效；`HTTP 400`：参数不合法或 `invite_hook_url` 不在白名单；`HTTP 502`：下游建房失败。
- **同一发起人已有进行中的其他会议（防重复建会）**：返回 `HTTP 200`，`status: false`，`code: "HOST_HAS_ACTIVE_MEETING"`，并附带进行中的原会议信息，供 OA 前端弹窗提示用户“返回原会议”或“先结束原会议”（注意：返回原会议时，由 OA 调 `3.2 /auth/room/getJoinToken` 现取 token）：
```json
{
  "status": false,
  "code": "HOST_HAS_ACTIVE_MEETING",
  "msg": "您当前有进行中的会议《项目紧急评审会》，请先返回或结束原会议后再新建",
  "data": {
    "room_id": "oa-mtg-20261211-001",
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_title": "项目紧急评审会",
    "oa_meeting_id": "MTG_99812"
  }
}
```

---

### 3.2 现场签发入会 Token（被邀请人点通知 / 掉线重进）

- **地址**：`POST https://<会议地址>/auth/room/getJoinToken`
- **鉴权**：`API-KEY` + `HASH-SIGNATURE`
- **调用时机**：被邀请人点击 OA 通知里的入会链接时（或任何人掉线/刷新重进时），OA 后端校验其 OA 登录态后**现场调用**。Token 默认 **10 分钟有效**，切勿提前批量预签。

**请求示例**：
```json
{
  "room_id": "oa-mtg-20261211-001",
  "user_info": {
    "user_id": "emp_1002",
    "name": "李四",
    "is_admin": false,
    "user_metadata": {
      "ex_user_id": "emp_1002"
    }
  }
}
```

**成功响应（HTTP 200）**：
```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS",
  "token": "eyJhbGciOiJIUzI1NiIs..."
}
```

**前端打开会场链接**：
```text
https://<会议地址>/?access_token=<上面返回的 token>
```

> 若会议已结束，本接口会返回 `status: false`、`status_code: "ROOM_NOT_FOUND"`，OA 中转页直接提示“会议已结束”即可。

---

## 4. OA 后端需提供给我方的 2 个接口

扩展服务 `plugnmeet-oa-ext` 调用 OA 时，统一附带双方约定的鉴权请求头（默认 `X-OA-Ext-Token: <共享密钥>`），超时 `5s`。

### 4.1 组织架构 / 人员查询接口

- **地址**：`GET {org_api_url}`（在扩展服务配置中登记）
- **Query 参数**：
  - `operator_user_id`：当前会场操作人 ID（供 OA 按需做部门可见权限过滤）
  - `dept_id`：部门 ID（可选）
  - `keyword`：姓名 / 工号 / 部门搜索关键词（可选）

**推荐响应格式（HTTP 200）**：
```json
{
  "status": true,
  "msg": "success",
  "departments": [
    { "dept_id": "d_01", "name": "信息中心", "parent_id": "0" }
  ],
  "users": [
    { "user_id": "emp_1002", "name": "李四", "department": "信息中心", "avatar": "" }
  ]
}
```

> **兼容已有的 OA 接口**：扩展服务自动兼容 `data.users`、`data`（直接数组）、`list` 以及 `userId`/`userName`/`deptName` 等驼峰字段。只需保证 `user_id` 与调 `3.2 getJoinToken` 时的 `user_id` 一致即可。

---

### 4.2 会中邀请通知回调接口

- **地址**：`POST {invite_hook_url}`（建会 `3.1` 传入或全局默认）
- **说明**：
  - 会议后端在回调前**已过滤已在会内的人员并去重**；
  - 回调**不传 `access_token`**，OA 收到后发站内/移动端通知，链接指向 **OA 自己的入会中转页**（带 `room_id` / `oa_meeting_id`），用户点开时再走 `3.2` 现取 token。

**我方推送的 JSON Body**：
```json
{
  "room_id": "oa-mtg-20261211-001",
  "room_sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
  "oa_meeting_id": "MTG_99812",
  "room_title": "项目紧急评审会",
  "inviter": {
    "user_id": "emp_1001",
    "ex_user_id": "emp_1001",
    "name": "张三"
  },
  "invitees": [
    { "user_id": "emp_1002", "name": "李四", "department": "信息中心" }
  ],
  "invited_at": 1765422000
}
```

**OA 响应要求**：成功返回 HTTP `200` 及 `{"status": true, "msg": "ok"}`；失败返回非 `2xx` 或 `{"status": false, "msg": "失败原因"}`（会直接提示给发起邀请的参会人）。

---

## 5. 联调前 5 分钟核对清单

1. [ ] OA 侧提供以下 4 项配置给我方写入 `oa-ext-config.yaml`：`org_api_url`、`default_invite_hook_url`、`allowed_hook_hosts`（OA 回调域名/IP 白名单）、出向鉴权头名称与密钥。
2. [ ] 我方提供给 OA：`https://<会议地址>`、`API-KEY`、`SECRET` 以及内网自签证书（用于 OA 后端信任）。
3. [ ] 联调 `3.1` 即时建会，确认返回 `join_url` 且打开直接进会（无设备确认页、无等候室）。
4. [ ] 联调会中点击“邀请参会者”，确认拉出 OA 人员列表且已在会人员自动置灰。
5. [ ] 联调发送邀请，确认 OA 收到 `4.2` 回调并发出通知；被邀请人点击通知后，OA 调 `3.2` 现取 token 成功进会。
6. [ ] 验证被邀请人刷新页面或 15 分钟后再次点击原 OA 通知链接，仍可正常重新进会。
