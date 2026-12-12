# plugNMeet 基础能力 API 对接文档（面向 OA 后端开发）

## 0. 版本说明

- **适用版本（基线源码）**：
  - 服务端 `plugNMeet-server`：分支 `fix/createroom-nil-pointer`（commit `7560e42`，基于 tag `v2.5.7` @ `f84dd8b`，含建房 500 缺陷修复）
  - 协议库 `plugnmeet-protocol`：tag `v1.6.3`（commit `f2a4e73`）
  - 客户端 `plugNMeet-client`：tag `v2.5.6`（commit `3f56d499`，含 OA 定制的跳过 landing 页与会中邀请弹窗配置）
  - 扩展服务 `plugnmeet-oa-ext`：`v1.0.0`（独立轻量 Go 容器，挂载于 Nginx 443 `/ext/*`，负责即时建会封装、会中组织架构代理与邀请通知回调，零侵入 `plugNMeet-server`）
- **目标读者**：OA 后端开发人员。
- **职责分工**：本文档覆盖 **plugNMeet 与扩展服务提供的服务端 API（OA 后端调用）**、**plugNMeet 推送的原生 Webhook 事件（OA 后端接收）**，以及 **会中邀请场景下 OA 侧需提供的 2 个配合接口（组织架构查询与邀请通知回调）**。
- **统一接入入口**：所有接口均通过部署在 **Nginx 443 端口**的统一 HTTPS 地址访问（`https://<会议域名或IP>`）；若内网联调阶段使用自签证书，OA 后端 HTTP 客户端需导入并信任该证书。
- **出处约定**：文中括号内标注源码文件与行号，例如（`router.go:151`）。`plugNMeet-server` 行号以 `fix/createroom-nil-pointer`（`7560e42`）为准；若后续向该分支追加提交，需重新核对行号（建议部署后打固定 tag）。

### 0.1 整体调用流程（快速上手）

整份文档涉及 **1 个扩展建会接口（`2.0`）+ 18 个原生接口（`2.1–2.18`）+ 12 个原生 Webhook（`3.3`）+ 2 个 OA 侧配合接口（`4.1–4.2`）**，服务于 **4 条完整业务链路**。先看一场会议从即时发起、会中邀人到归档的完整时序：

```mermaid
sequenceDiagram
    participant OAFE as OA 前端 / 参会人浏览器
    participant OABE as OA 后端
    participant EXT as 会议扩展服务 (Nginx 443 /ext/*)
    participant PNM as plugNMeet 服务端 (Nginx 443 /auth/*)

    Note over OAFE,PNM: ① 即时建会与发起人进会（/ext/oa/* 与 /auth/* 均走 POST + HMAC 签名）
    OAFE->>OABE: 点击“发起会议”
    OABE->>EXT: POST /ext/oa/meeting/create (2.0，传建会参数 + 发起人 + invite_hook_url + webhook_url)
    EXT->>PNM: 内网调用 create + getJoinToken (host is_admin=true)
    EXT-->>OABE: 返回 room_id、sid、access_token、join_url
    PNM--)OABE: Webhook: room_created (3.3.1)
    OABE-->>OAFE: 返回 join_url，直接打开会场页

    Note over OAFE,OABE: ② 会中邀请参会者（所有人可用）与被邀请人入会
    OAFE->>EXT: 会中点“邀请参会者” → GET /ext/client/org/tree (带会议 JWT)
    EXT->>OABE: GET {org_api_url} (4.1，查询组织架构/人员)
    OABE-->>EXT: 返回组织与人员列表
    EXT-->>OAFE: 展示人员（自动标记已在会人员）

    OAFE->>EXT: 勾选发送 → POST /ext/client/meeting/invite (带会议 JWT)
    EXT->>OABE: POST {invite_hook_url} (4.2，仅传房间与被邀请人名单，不传 token)
    OABE-->>OABE: 发送 OA 站内/移动端通知（附 OA 自身入会中转链接）

    OAFE->>OABE: 被邀请人点击 OA 通知链接（或掉线重进）
    OABE->>PNM: POST /auth/room/getJoinToken (2.3，现场签发 10 分钟有效 token)
    PNM-->>OABE: 返回入会 token
    OABE-->>OAFE: 302 跳转/打开 https://{会议地址}/?access_token={token}

    Note over OABE,PNM: ③ 会中实时事件与控制
    PNM--)OABE: Webhook: room_started / participant_joined / participant_left (3.3.2, 3.3.4-3.3.5)
    PNM--)OABE: Webhook: start_recording / end_recording (3.3.7-3.3.8)
    OABE->>PNM: 按需巡检 getActiveRoomInfo(s) (2.4-2.5) / 提前结束 endRoom (2.6)

    Note over OABE,PNM: ④ 会议结束、录制归档与考勤拉取
    PNM--)OABE: Webhook: room_finished / session_ended (3.3.3)
    PNM--)OABE: Webhook: recording_proceeded（云录制可下载，3.3.9）
    OABE->>PNM: POST /auth/recording/getDownloadToken (2.13)
    OABE->>PNM: GET /download/recording/:token (2.14，不走 HMAC)

    PNM--)OABE: Webhook: analytics_proceeded（考勤已生成，3.3.6）
    OABE->>PNM: POST /auth/analytics/getDownloadToken (2.16)
    OABE->>PNM: GET /download/analytics/:token (2.17，不走 HMAC)
```

**按场景速查调用顺序（点击对应章节查看细节）**：

1. **即时建会与发起人进会**（必接）：
   - 发起人点击建会时，OA 后端调 `2.0 POST /ext/oa/meeting/create`（传入建会内容、发起人信息、`webhook_url`、`invite_hook_url`），**一次返回** `room_id`、`access_token` 及可直接打开的 `join_url`，默认关闭等候室。
   - 若某场景不需要会中邀请回调，也可直接调原生 `2.1 /auth/room/create` + `2.3 /auth/room/getJoinToken`。
2. **会中邀请与被邀请人入会**（必接）：
   - 会场内任意参会人点击“邀请参会者”时，会议后端会调用 OA 的 `4.1` 组织架构接口展示人员，确认发送后回调 OA 的 `4.2 invite_hook_url`（**不预发 `access_token`**，避免 10 分钟过期、重复邀请踢人及链接转发冒用）。
   - OA 通知里附带 **OA 自己的入会中转链接**；被邀请人点击后（或任何人刷新/掉线重进时），OA 后端校验 OA 登录态，现场调用 `2.3 /auth/room/getJoinToken` 现取现发，再跳转 `https://<会议地址>/?access_token=<token>`。
3. **会中巡检与结束**（按需）：
   - 实时签到/离会以 Webhook `3.3.4 participant_joined`、`3.3.5 participant_left` 为主；对账或兜底巡检调 `2.4 getActiveRoomInfo` / `2.5 getActiveRoomsInfo`。
   - OA 侧需要提前散会时调 `2.6 endRoom`。
4. **云录制与归档**（按需）：
   - 建会时开启 `enable_cloud_recording: true`（自动录再开 `auto_cloud_recording: true`；原生建房对应 `recording_features`）。
   - 收到 **`3.3.9 recording_proceeded`**（不是 `end_recording`）表示已转码入库可下载；随后拿 `record_id` 调 `2.13 getDownloadToken` → `2.14 GET /download/recording/:token` 下载归档。
   - 补录/管理操作：`2.8 fetch`（查列表）、`2.9 info`（查详情）、`2.10 updateMetadata`（改归档信息）、`2.11 mergeRecordings`（多段合并）、`2.12 delete`（删除）。
5. **会后考勤拉取**（按需）：
   - 建房时保持 `enable_analytics = true`（`2.0` 默认已开启）；会后收到 **`3.3.6 analytics_proceeded`**（或通过 `2.7 fetchPastRooms` / `2.15 /auth/analytics/fetch` 查到 `file_id`）。
   - 调 `2.16 /auth/analytics/getDownloadToken` → `2.17 GET /download/analytics/:token` 下载考勤 JSON（进出时间、发言时长均在该文件内）。
6. **其他辅助接口**：
   - `2.18 /auth/getClientFiles` 仅在 OA 自己写 HTML 宿主页面嵌入官方前端 JS/CSS 时使用；若直接跳转会场 URL 入会，可忽略该接口。

---

## 1. 鉴权

### 1.1 两类接口的请求与鉴权方式

OA 后端调用我方接口（均经 **Nginx 443** 访问）分为两类，鉴权方式不同：

1. **管理与扩展接口 `/ext/oa/*` 与 `/auth/*`**（`plugnmeet-oa-ext` 与 `router.go:147-186`）：
   - 全部为 **`POST`** 请求，`Content-Type: application/json`。
   - 两者**复用完全相同的鉴权机制**：通过请求头 `API-KEY` + `HASH-SIGNATURE` 完成（`pkg/controllers/auth.go:50-91`、`plugnmeet-oa-ext/internal/auth/hmac.go`）。
   - `HASH-SIGNATURE` 算法：使用 **HMAC-SHA256**，以服务端 **API Secret** 作为密钥，对**原始 JSON 请求体字节流**计算摘要，结果编码为**十六进制小写字符串**（`pkg/controllers/auth.go:68, 81, 84-85`；另见 `plugNMeet-sdk-js/src/ApiTransport.ts:30-39`）。
2. **文件下载接口 `/download/*`**（`router.go:127-128`）：
   - 为 **`GET` / `HEAD`** 请求，**不使用** `API-KEY` / `HASH-SIGNATURE` 请求头。
   - 需先调用对应的 `getDownloadToken` 接口取得一次性/短效下载 JWT，再将该 JWT 填入 URL 路径参数 `:token`（`pkg/controllers/recording.go:162-172`、`pkg/controllers/analytics.go:138-147`）。

### 1.2 `/ext/oa/*` 与 `/auth/*` 签名计算步骤与 cURL 示例

1. 构造完整 JSON 请求体原始字符串 `BODY`（确保签名的字节串与实际发送的 HTTP Body 完全一致，无额外换行或空格变化；无入参接口可传 `{}`）。
2. 使用 HMAC-SHA256，密钥为 `<secret>`，消息为 `BODY` 的 UTF-8 原始字节。
3. 将二进制摘要转为**小写十六进制（hex）**字符串，放入请求头 `HASH-SIGNATURE`。
4. 同时设置请求头 `API-KEY: <api-key>` 与 `Content-Type: application/json`，以 `POST` 方式提交。

```bash
HOST="https://<meeting-host>"
API_KEY="<api-key>"
SECRET="<secret>"
BODY='{"room_id":"oa-mtg-20261210-001"}'

SIGNATURE=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')

curl -X POST "${HOST}/auth/room/isRoomActive" \
  -H "Content-Type: application/json" \
  -H "API-KEY: ${API_KEY}" \
  -H "HASH-SIGNATURE: ${SIGNATURE}" \
  -d "$BODY"
```

### 1.3 响应格式与序列化约定

- **无统一 `res` 包装**：每个 `/auth/*` 接口直接返回各自 Protobuf `*Res` 消息的 JSON 序列化结果（`plugnmeet-protocol/utils/common.go:84-91`）。
- **序列化选项**：服务端使用 `protojson.MarshalOptions{EmitUnpopulated: true, UseProtoNames: true}`（`plugnmeet-protocol/utils/common.go:23-26`）：
  - 所有字段名均为 **snake_case**（与 `.proto` 定义一致）。
  - 顶层均包含 `status`（`bool`）、`msg`（`string`）、`status_code`（`StatusCode` 枚举字符串，定义见 `plugnmeet_common_api.proto:10-26`），再附加各接口专属字段（如建房为 `room_info`，发 token 为 `token`，分页查询为 `result`）。
  - `int64` / `uint64` 字段按 ProtoJSON 规范序列化为**字符串**（如 `"creation_time": "1765324800"`），OA 解析时请兼容字符串数字。
  - **注意**：个别接口（`POST /auth/analytics/fetch`、`POST /auth/analytics/getDownloadToken`、`POST /auth/getClientFiles`）在控制器构造成功响应时未显式赋值 `status_code`（`pkg/controllers/analytics.go:79-83, 128-132`、`pkg/controllers/file.go:333-341`），因 `EmitUnpopulated: true` 会返回 `"status_code": "UNKNOWN_STATUS"`；**业务判断请统一以 `status === true` 为准**。
  - 请求体解析使用 `protojson.UnmarshalOptions{DiscardUnknown: true}`（`pkg/controllers/analytics.go:19-21`），多余未知字段会被忽略，但所有校验规则由 `protovalidate` 严格检查（`pkg/controllers/analytics.go:23-41`）。

**错误响应示例 1：鉴权失败**（HTTP `401`，`pkg/controllers/auth.go:85-88`）

```json
{
  "status": false,
  "msg": "Failed to verify provided authentication details.",
  "status_code": "INVALID_TOKEN_OR_SIGNATURE"
}
```

**错误响应示例 2：房间不存在**（HTTP `200`，业务错误通过 `status: false` 表达，`pkg/controllers/user.go:66-68`）

```json
{
  "status": false,
  "msg": "room is not active",
  "status_code": "ROOM_NOT_FOUND"
}
```

> **安全红线**：`api_key` 与 `secret` 仅允许存放在 OA 服务端，严禁下发至浏览器/客户端或写入明文日志；`/auth/*` 管理接口仅允许 OA 后端经内网或受控出口调用。

---

## 2. 接口列表（OA 调我们）

### 路由总览（来源：`plugnmeet-oa-ext` 与 `plugNMeet-server/pkg/app/router.go`）

| 序号 | 接口 | 方法与路径 | 路由来源 | 用途 |
|---|---|---|---|---|
| **2.0** | **即时建会（OA 首选）** | **`POST /ext/oa/meeting/create`** | **`plugnmeet-oa-ext`** | **一步完成建房 + 登记邀请回调 Hook + 签发发起人 token 与 `join_url`** |
| 2.1 | 原生建房（底层） | `POST /auth/room/create` | `router.go:151` | 仅创建房间（不返回 token、不绑定会中邀请回调） |
| 2.2 | 查房是否活跃 | `POST /auth/room/isRoomActive` | `router.go:153` | 入会前校验房间是否活跃 |
| 2.3 | 发入会 token（现取现发） | `POST /auth/room/getJoinToken` | `router.go:152` | 被邀请人点通知入会或掉线重进时现取，默认 10 分钟有效 |
| 2.4 | 查单个活跃房间 | `POST /auth/room/getActiveRoomInfo` | `router.go:154` | 单房间对账、查当前在线人员 |
| 2.5 | 查全部活跃房间 | `POST /auth/room/getActiveRoomsInfo` | `router.go:155` | 全局巡检、对账 |
| 2.6 | 结束房间 | `POST /auth/room/endRoom` | `router.go:156` | 提前强制结束会议 |
| 2.7 | 查历史房间 | `POST /auth/room/fetchPastRooms` | `router.go:157` | 分页查询已结束的历史会话 |
| 2.8 | 查录制列表 | `POST /auth/recording/fetch` | `router.go:163` | 按 `room_id`/`room_sid` 查录制 |
| 2.9 | 查单条录制信息 | `POST /auth/recording/info` | `router.go:164` | 查单条录制详情及关联房间信息 |
| 2.10 | 修改录制元数据 | `POST /auth/recording/updateMetadata` | `router.go:165` | 更新录制标题、描述、字幕或扩展字段 |
| 2.11 | 合并分段录制 | `POST /auth/recording/mergeRecordings` | `router.go:166` | 异步将多段录制合并为一个文件 |
| 2.12 | 删除录制 | `POST /auth/recording/delete` | `router.go:167` | 删除录制记录（开启备份时文件入备份目录保留 72 小时） |
| 2.13 | 取录制下载 token | `POST /auth/recording/getDownloadToken` | `router.go:168` | 获取录制下载短效 JWT |
| 2.14 | 下载录制文件 | `GET /download/recording/:token` | `router.go:127` | 凭上一步 token 下载录制文件 |
| 2.15 | 查考勤分析列表 | `POST /auth/analytics/fetch` | `router.go:174` | 查询考勤分析文件列表（获取 `file_id`） |
| 2.16 | 取考勤下载 token | `POST /auth/analytics/getDownloadToken` | `router.go:176` | 获取考勤分析 JSON 的下载 token |
| 2.17 | 下载考勤分析文件 | `GET /download/analytics/:token` | `router.go:128` | 下载考勤 JSON（含进出时间、发言时长） |
| 2.18 | 取客户端文件 | `POST /auth/getClientFiles` | `router.go:148` | OA 页面嵌入官方客户端时获取 JS/CSS 列表 |

---

### 2.0 即时建会（OA 首选）：`POST /ext/oa/meeting/create`

- **用途**：OA 后端发起即时会议的**推荐入口**。内部依次完成：① 调 plugNMeet 建房（默认关闭等候室、开启考勤统计）；② 将本场 `invite_hook_url` 与 `oa_meeting_id` 写入 Redis（TTL 24h）供会中邀请使用；③ 为发起人签发 `is_admin: true` 的入会 `access_token` 与 `join_url`（`plugnmeet-oa-ext/internal/handler/meeting.go`）。
- **鉴权**：与 `/auth/*` 一致，携带 `API-KEY` + `HASH-SIGNATURE` 请求头（经 Nginx 443 访问）。
- **请求体字段表**：

| 字段名 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `room_id` | `string` | 是 | 房间唯一标识，仅允许 `^[a-zA-Z0-9-_]+$` |
| `oa_meeting_id` | `string` | 否 | OA 侧会议主键 ID（会存入 `extra_data` 并在 `4.2` 邀请回调中原样回传） |
| `room_title` | `string` | 是 | 会议标题 |
| `room_type` | `string` | 否 | 会议类型：`meeting`（默认，普通互动会）或 `live`（讲座式直播：仅主持人可开摄像头，普通参会人默认静音并锁定开麦/视频/共享/白板） |
| `welcome_message` | `string` | 否 | 进房欢迎语 |
| `empty_timeout` | `uint32` | 否 | 无人时自动关闭超时（秒，默认 `1800`） |
| `max_participants` | `uint32` | 否 | 最大参会人数（不传或 `0` 表示按服务端默认不限） |
| `room_duration` | `uint64` | 否 | 会议最长时长（分钟；到期自动结束） |
| `enable_cloud_recording` | `bool` | 否 | 是否允许云录制（默认 `false`；开启后自动禁止浏览器本地录制） |
| `auto_cloud_recording` | `bool` | 否 | 进房是否自动启动云录制（默认 `false`；为 `true` 时自动开启 `enable_cloud_recording`） |
| `webhook_url` | `string` | 否 | 本场会议的 **plugNMeet 原生事件回调地址**（接收第 3 章的 `room_created`、`participant_joined`、`RECORDING_PROCEEDED` 等事件） |
| `invite_hook_url` | `string` | 否 | 本场会议的 **会中邀请通知回调地址**（接收 `4.2` 邀请人员列表；不传则回退至扩展服务全局默认配置；Host 必须在白名单内） |
| `logout_url` | `string` | 否 | 退会后跳转地址（须为合法 URI） |
| `host` | `object` | 是 | 会议发起人信息（服务端自动赋予 `is_admin: true`） |
| `host.user_id` | `string` | 是 | 发起人唯一 ID，仅允许 `^[a-zA-Z0-9-_]+$` |
| `host.ex_user_id` | `string` | 否 | 发起人在 OA 中的工号/用户 ID（不传默认回填 `host.user_id`） |
| `host.name` | `string` | 是 | 发起人显示姓名 |
| `host.profile_pic` | `string` | 否 | 发起人头像 URI |

> **注意区分两个回调地址**：`webhook_url` 仅接收 plugNMeet 原生房间/录制事件（第 3 章标准协议）；`invite_hook_url` 仅接收会中“邀请参会者”通知（`4.2` 协议）。两者数据结构不同，请分开路由处理，切勿混用同一个接收接口。

- **最小可用请求示例**：

```json
{
  "room_id": "oa-mtg-20261211-001",
  "oa_meeting_id": "MTG_99812",
  "room_title": "项目紧急评审会",
  "room_type": "meeting",
  "enable_cloud_recording": true,
  "webhook_url": "https://<oa-host>/api/plugnmeet/events",
  "invite_hook_url": "https://<oa-host>/api/plugnmeet/invite-notify",
  "host": {
    "user_id": "emp_1001",
    "name": "张三"
  }
}
```

- **成功响应示例**（HTTP `200`）：

```json
{
  "status": true,
  "msg": "success",
  "data": {
    "room_id": "oa-mtg-20261211-001",
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "access_token": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9...",
    "join_url": "https://<meeting-host>/?access_token=eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9..."
  }
}
```

- **典型错误**：
  - `API-KEY` 或 `HASH-SIGNATURE` 无效：HTTP `401`，`{"status": false, "msg": "invalid API-KEY or HASH-SIGNATURE"}`。
  - 参数缺失、ID 含非法字符，或 `invite_hook_url` 不在允许的 OA Host 白名单内：HTTP `400`，`{"status": false, "msg": "..."}`。
  - 下游 plugNMeet 建房或签发 token 失败：HTTP `502`，`{"status": false, "msg": "..."}`。

---

### 2.1 原生建房（底层）：`POST /auth/room/create`

> **选用提示**：即时建会并需要会中邀请通知回调时，请优先使用 **`2.0 POST /ext/oa/meeting/create`**。本接口为 plugNMeet 原生底层建房接口，仅创建房间，不返回发起人 `access_token`，也不会登记会中邀请的 `invite_hook_url`。

- **用途**：创建新的会议房间；若同 `room_id` 当前仍处于活跃状态，则幂等返回该活跃房间信息（`router.go:151`、`pkg/controllers/room.go:33-52`、`pkg/models/room_create.go:66-76, 150-189`）。
- **请求体字段表**（`CreateRoomReq`，`plugnmeet_create_room.proto:14-49, 51-81, 143-146, 183-196`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `room_id` | `string` | 是 | 房间唯一标识，仅允许 ASCII 字母、数字、`-`、`_`（正则 `^[a-zA-Z0-9-_]+$`），且不能含内部保留模式 | `plugnmeet_create_room.proto:15-19`、`pkg/models/room_create.go:29-38` |
| `empty_timeout` | `uint32` | 否 | 无人时自动关闭超时（秒，须 `> 0`；未传或 `< 120` 时默认 `1800` 秒） | `plugnmeet_create_room.proto:20`、`pkg/models/room_create.go:292-295` |
| `max_participants` | `uint32` | 否 | 最大参会人数（须 `> 0`；不传则按服务端上限或无限制） | `plugnmeet_create_room.proto:21`、`pkg/models/room_create.go:272-280` |
| `metadata` | `object` | 是 | 房间元数据（`RoomMetadata`） | `plugnmeet_create_room.proto:22, 25-49` |
| `metadata.room_title` | `string` | 是 | 会议标题 | `plugnmeet_create_room.proto:26` |
| `metadata.welcome_message` | `string` | 否 | 进房欢迎语 | `plugnmeet_create_room.proto:27` |
| `metadata.webhook_url` | `string` | 否 | 本场会议专用 Webhook 地址（须为合法 URI；需服务端开启 `enable_for_per_meeting` 才生效） | `plugnmeet_create_room.proto:36`、`pkg/helpers/webhook_notifier.go:185-191` |
| `metadata.logout_url` | `string` | 否 | 退会后跳转地址（须为合法 URI） | `plugnmeet_create_room.proto:38` |
| `metadata.room_features` | `object` | 是 | 房间功能开关集合（`RoomCreateFeatures`；未传的子项按默认值补全，`utils/default_variables.go:85-110`） | `plugnmeet_create_room.proto:39, 51-81` |
| `metadata.room_features.allow_webcams` | `bool` | 否 | 是否允许开启摄像头（默认 `true`） | `plugnmeet_create_room.proto:52` |
| `metadata.room_features.mute_on_start` | `bool` | 否 | 入会默认静音（默认 `false`） | `plugnmeet_create_room.proto:53` |
| `metadata.room_features.allow_screen_share` | `bool` | 否 | 是否允许屏幕共享（默认 `true`） | `plugnmeet_create_room.proto:54` |
| `metadata.room_features.admin_only_webcams` | `bool` | 否 | 仅主持人可开摄像头（默认 `false`） | `plugnmeet_create_room.proto:59` |
| `metadata.room_features.room_duration` | `uint64` | 否 | 会议最大时长（分钟）；到期自动结束 | `plugnmeet_create_room.proto:60` |
| `metadata.room_features.enable_analytics` | `bool` | 否 | 是否生成考勤分析报告（默认 `true`） | `plugnmeet_create_room.proto:61` |
| `metadata.room_features.waiting_room_features.is_active` | `bool` | 否 | 是否开启等候室（默认 `false`，建议显式传 `false`） | `plugnmeet_create_room.proto:71, 143-146` |
| `metadata.room_features.recording_features` | `object` | 否 | 录制配置：`is_allow`、`is_allow_cloud`、`enable_auto_cloud_recording`、`is_allow_local`、`only_record_admin_webcams` | `plugnmeet_create_room.proto:66, 189-196` |
| `metadata.room_features.external_broadcasting_features` | `object` | 否 | 对外推流配置：`is_allow`、`is_allow_rtmp`（替代已废弃的 `allow_rtmp`） | `plugnmeet_create_room.proto:79, 183-187` |
| `metadata.default_lock_settings` | `object` | 否 | 普通参会人默认锁定项（如 `lock_microphone`、`lock_webcam`、`lock_screen_sharing`、`lock_whiteboard`、`lock_shared_notepad` 等） | `plugnmeet_create_room.proto:40`、`plugnmeet_gen_token.proto:65-76` |
| `metadata.extra_data` | `map<string,string>` | 否 | 业务扩展键值对，服务端原样透传不解读（可放 OA 会议类型、业务 ID） | `plugnmeet_create_room.proto:48` |

> **内部保留字段禁止传非零值**：`metadata.is_recording`、`metadata.is_active_rtmp`、`metadata.is_breakout_room` 必须为 `false`（或不传）；`metadata.parent_room_id`、`metadata.metadata_id` 必须为空；`metadata.started_at` 必须为 `0`，否则触发 `INVALID_PARAMETERS`（`plugnmeet_create_room.proto:28-37, 43-47`）。

- **最小可用请求示例**：

```json
{
  "room_id": "oa-mtg-20261210-001",
  "metadata": {
    "room_title": "项目周例会",
    "webhook_url": "https://<oa-host>/api/plugnmeet/webhook",
    "room_features": {
      "allow_webcams": true,
      "mute_on_start": false,
      "enable_analytics": true,
      "waiting_room_features": {
        "is_active": false
      },
      "recording_features": {
        "is_allow": true,
        "is_allow_cloud": true,
        "enable_auto_cloud_recording": false,
        "is_allow_local": false
      },
      "external_broadcasting_features": {
        "is_allow": false,
        "is_allow_rtmp": false
      }
    },
    "extra_data": {
      "oa_type": "meeting"
    }
  }
}
```

- **成功响应示例**（`CreateRoomRes`，`plugnmeet_create_room.proto:322-327`、`plugnmeet_auth_room.proto:24-37`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS",
  "room_info": {
    "room_title": "项目周例会",
    "room_id": "oa-mtg-20261210-001",
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "joined_participants": "0",
    "is_running": 1,
    "is_recording": 0,
    "is_active_rtmp": 0,
    "webhook_url": "https://<oa-host>/api/plugnmeet/webhook",
    "is_breakout_room": 0,
    "parent_room_id": "",
    "creation_time": "1765324800",
    "metadata": "{\"room_title\":\"项目周例会\",...}"
  }
}
```

- **典型错误**：
  - `room_id` 含非法字符（如中文、空格）或缺少 `metadata.room_title` / `metadata.room_features`：`status: false`、`status_code: "INVALID_PARAMETERS"`（`pkg/controllers/room.go:35-37`）。
  - `metadata.webhook_url` 不是合法 URI：`status: false`、`status_code: "INVALID_PARAMETERS"`（`plugnmeet_create_room.proto:36`）。

---

### 2.2 查房是否活跃：`POST /auth/room/isRoomActive`

- **用途**：入会前校验房间是否处于活跃状态，以 NATS 实时状态为准（`router.go:153`、`pkg/controllers/room.go:55-63`、`pkg/models/room_info.go:15-46`）。
- **请求体字段表**（`IsRoomActiveReq`，`plugnmeet_auth_room.proto:49-51`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `room_id` | `string` | 是 | 房间 ID | `plugnmeet_auth_room.proto:50` |

- **最小可用请求示例**：

```json
{
  "room_id": "oa-mtg-20261210-001"
}
```

- **成功响应示例**（`IsRoomActiveRes`，`plugnmeet_auth_room.proto:53-58`）：

```json
{
  "status": true,
  "msg": "room is active",
  "status_code": "SUCCESS",
  "is_active": true
}
```

- **典型错误 / 非活跃返回**：
  - 房间不存在时，注意 `status` 仍为 `true`，但 `is_active` 为 `false`、`msg` 为 `"room not found"`、`status_code` 为 `"ROOM_NOT_FOUND"`；房间已结束时 `is_active` 为 `false`、`status_code` 为 `"ROOM_NOT_ACTIVE"`（`pkg/models/room_info.go:16-43`）。
  - 缺少 `room_id`：`status: false`、`status_code: "INVALID_PARAMETERS"`（`pkg/controllers/room.go:57-59`）。

---

### 2.3 发入会 token：`POST /auth/room/getJoinToken`

- **用途**：为单个参会人签发短效入会 JWT（默认 10 分钟有效），**入会前现取现用**。适用于：**被邀请人点击 OA 通知链接入会**、发起人/参会人刷新或掉线重进等场景（`router.go:152`、`pkg/controllers/user.go:45-83`、`pkg/models/user_join.go:19-184`）。
- **请求体字段表**（`GenerateTokenReq` / `UserInfo` / `UserMetadata`，`plugnmeet_gen_token.proto:11-55`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `room_id` | `string` | 是 | 房间 ID（须匹配 `^[a-zA-Z0-9-_]+$` 且房间处于活跃态） | `plugnmeet_gen_token.proto:12-16`、`pkg/controllers/user.go:62-68` |
| `user_info` | `object` | 是 | 参会人信息（`UserInfo`） | `plugnmeet_gen_token.proto:17, 20-27` |
| `user_info.name` | `string` | 是 | 参会人显示名称（不可为系统保留名） | `plugnmeet_gen_token.proto:21`、`pkg/models/user_join.go:33-37` |
| `user_info.user_id` | `string` | 是* | 参会人唯一 ID，仅允许 `^[a-zA-Z0-9-_]+$`；当房间开启 `auto_gen_user_id` 时服务端会自动生成 UUID 覆盖，否则必传合法值 | `plugnmeet_gen_token.proto:22`、`pkg/models/user_join.go:84-93, 116-131` |
| `user_info.is_admin` | `bool` | 否 | 是否主持人/管理员（默认 `false`） | `plugnmeet_gen_token.proto:23` |
| `user_info.is_hidden` | `bool` | 否 | 是否隐藏参会人身份（默认 `false`） | `plugnmeet_gen_token.proto:24` |
| `user_info.client_type` | `string` / `enum` | 否 | 客户端类型：`WEB`（默认，标准 Web 客户端）或 `HYBRID_WEB`（原生壳 WebView 混合模式） | `plugnmeet_gen_token.proto:26`、`plugnmeet_nats_msg.proto:105-108` |
| `user_info.user_metadata` | `object` | 否 | 用户扩展元数据（`UserMetadata`，嵌套在 `user_info` 下） | `plugnmeet_gen_token.proto:25, 35-55` |
| `user_info.user_metadata.ex_user_id` | `string` | 否 | 外部业务用户 ID（如 OA 工号）；未传时服务端默认回填为 `user_info.user_id` | `plugnmeet_gen_token.proto:53`、`pkg/models/user_join.go:77-80` |
| `user_info.user_metadata.profile_pic` | `string` | 否 | 头像 URI（若传须为合法 URI） | `plugnmeet_gen_token.proto:36` |
| `user_info.user_metadata.preferred_lang` | `string` | 否 | 偏好语言 | `plugnmeet_gen_token.proto:42` |
| `user_info.user_metadata.extra_data` | `map<string,string>` | 否 | 业务扩展键值对 | `plugnmeet_gen_token.proto:51` |

> **说明**：若同一 `user_id` 已在房内在线（且未开 `auto_gen_user_id`），重新调用本接口会先踢出旧连接再签发新 token（`pkg/models/user_join.go:94-112`）。内部托管字段 `user_metadata.is_presenter`、`user_metadata.wait_for_approval` 必须为 `false`（或不传），`user_metadata.metadata_id` 必须为空（`plugnmeet_gen_token.proto:39-49`）。

- **最小可用请求示例**：

```json
{
  "room_id": "oa-mtg-20261210-001",
  "user_info": {
    "name": "张三",
    "user_id": "user_1001",
    "is_admin": true,
    "is_hidden": false,
    "client_type": "WEB",
    "user_metadata": {
      "ex_user_id": "oa-emp-1001"
    }
  }
}
```

- **成功响应示例**（`GenerateTokenRes`，`plugnmeet_gen_token.proto:78-83`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS",
  "token": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.<payload>.<signature>"
}
```

- **典型错误**：
  - 房间未创建或已结束：`status: false`、`msg: "room is not active"`、`status_code: "ROOM_NOT_FOUND"`（`pkg/controllers/user.go:66-68`）。
  - 用户已被拉黑：`status: false`、`msg: "this user is blocked to join this session"`、`status_code: "USER_BLOCKED"`（`pkg/controllers/user.go:56-59`）。
  - `user_id` 含非法字符：`status: false`、`status_code: "INTERNAL_SERVER_ERROR"`（`pkg/models/user_join.go:116-120`、`pkg/controllers/user.go:71-73`）。

---

### 2.4 查单个活跃房间：`POST /auth/room/getActiveRoomInfo`

- **用途**：查询指定活跃房间的元数据及当前在线参会人列表，用于对账与状态巡检（`router.go:154`、`pkg/controllers/room.go:66-81`、`pkg/models/room_info.go:48-101`）。
- **请求体字段表**（`GetActiveRoomInfoReq`，`plugnmeet_auth_room.proto:12-14`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `room_id` | `string` | 是 | 房间 ID | `plugnmeet_auth_room.proto:13` |

- **最小可用请求示例**：

```json
{
  "room_id": "oa-mtg-20261210-001"
}
```

- **成功响应示例**（`GetActiveRoomInfoRes`，`plugnmeet_auth_room.proto:60-70`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS",
  "room": {
    "room_info": {
      "room_title": "项目周例会",
      "room_id": "oa-mtg-20261210-001",
      "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
      "joined_participants": "2",
      "is_running": 1,
      "is_recording": 0,
      "is_active_rtmp": 0,
      "webhook_url": "https://<oa-host>/api/plugnmeet/webhook",
      "is_breakout_room": 0,
      "parent_room_id": "",
      "creation_time": "1765324800",
      "metadata": "{\"room_title\":\"项目周例会\",...}"
    },
    "participants_info": [
      {
        "sid": "PA_abc123",
        "identity": "user_1001",
        "state": "ACTIVE",
        "name": "张三",
        "metadata": "{\"is_admin\":true,\"ex_user_id\":\"oa-emp-1001\",...}",
        "joined_at": "1765324820"
      }
    ]
  }
}
```

- **典型错误**：
  - 房间不在活跃态：`status: false`、`msg: "room not found in active state"`、`status_code: "ROOM_NOT_FOUND"`（`pkg/models/room_info.go:54-56`）。
  - DB 有记录但 NATS 已非活跃：`status: false`、`msg: "room is not active"`、`status_code: "ROOM_NOT_ACTIVE"`（`pkg/models/room_info.go:62-71`）。

---

### 2.5 查全部活跃房间：`POST /auth/room/getActiveRoomsInfo`

- **用途**：查询当前服务上所有活跃房间及其在线参会人列表，用于全局巡检与对账（`router.go:155`、`pkg/controllers/room.go:84-95`、`pkg/models/room_info.go:103-151`）。
- **请求体字段表**：无入参，请求体发送 `{}` 并对 `{}` 计算 `HASH-SIGNATURE`（`pkg/controllers/room.go:84-85`）。
- **最小可用请求示例**：

```json
{}
```

- **成功响应示例**（`GetActiveRoomsInfoRes`，`plugnmeet_auth_room.proto:60-63, 72-77`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS",
  "rooms": [
    {
      "room_info": {
        "room_title": "项目周例会",
        "room_id": "oa-mtg-20261210-001",
        "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
        "joined_participants": "2",
        "is_running": 1,
        "is_recording": 0,
        "is_active_rtmp": 0,
        "webhook_url": "https://<oa-host>/api/plugnmeet/webhook",
        "is_breakout_room": 0,
        "parent_room_id": "",
        "creation_time": "1765324800",
        "metadata": "{\"room_title\":\"项目周例会\",...}"
      },
      "participants_info": []
    }
  ]
}
```

- **典型错误**：
  - 当前无任何活跃房间：`status: false`、`msg: "no active room found"`、`status_code: "NOT_FOUND"`（`pkg/models/room_info.go:108-110`）。

---

### 2.6 结束房间：`POST /auth/room/endRoom`

- **用途**：强制提前结束会议，向客户端广播结束通知、停止录制器并触发异步清理与考勤导出（`router.go:156`、`pkg/controllers/room.go:98-106`、`pkg/models/room_end.go:27-114`）。
- **请求体字段表**（`RoomEndReq`，`plugnmeet_auth_room.proto:39-41`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `room_id` | `string` | 是 | 要结束的房间 ID | `plugnmeet_auth_room.proto:40` |

- **最小可用请求示例**：

```json
{
  "room_id": "oa-mtg-20261210-001"
}
```

- **成功响应示例**（`CommonResponse`，`plugnmeet_common_api.proto:28-32`、`pkg/controllers/room.go:104-105`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS"
}
```

- **典型错误**：
  - 房间不存在或已结束：`status: false`、`msg: "room not found or not active"`、`status_code: "ROOM_NOT_FOUND"`（`pkg/models/room_end.go:71-74`）。
  - 房间正在创建中导致锁等待失败：`status: false`、`msg: "failed to end room, it may be starting"`、`status_code: "INTERNAL_SERVER_ERROR"`（`pkg/models/room_end.go:36-39`）。

---

### 2.7 查历史房间：`POST /auth/room/fetchPastRooms`

- **用途**：分页查询已结束的历史会议记录（`is_running = 0`）；仅用于短期查询与对账，不要当作永久档案库（`router.go:157`、`pkg/controllers/room.go:109-133`、`pkg/models/room_info.go:153-199`）。
- **请求体字段表**（`FetchPastRoomsReq`，`plugnmeet_auth_room.proto:90-95`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `room_ids` | `string[]` | 否 | 按房间 ID 列表过滤；为空时查询全部历史房间 | `plugnmeet_auth_room.proto:91`、`pkg/services/db/room_info.go:89-91` |
| `from` | `uint32` | 否 | 分页偏移量（offset），默认 `0` | `plugnmeet_auth_room.proto:92` |
| `limit` | `uint32` | 否 | 每页条数；`<= 0` 默认 `20`，最大截断为 `100` | `plugnmeet_auth_room.proto:93`、`pkg/models/room_info.go:154-160` |
| `order_by` | `string` | 否 | 排序方向：`DESC`（默认）或 `ASC` | `plugnmeet_auth_room.proto:94`、`pkg/models/room_info.go:161-163` |

- **最小可用请求示例**：

```json
{
  "room_ids": ["oa-mtg-20261210-001"],
  "from": 0,
  "limit": 20,
  "order_by": "DESC"
}
```

- **成功响应示例**（`FetchPastRoomsRes`，`plugnmeet_auth_room.proto:79-88, 97-110`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS",
  "result": {
    "total_rooms": "1",
    "from": 0,
    "limit": 20,
    "order_by": "DESC",
    "rooms_list": [
      {
        "room_title": "项目周例会",
        "room_id": "oa-mtg-20261210-001",
        "room_sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
        "joined_participants": "5",
        "webhook_url": "https://<oa-host>/api/plugnmeet/webhook",
        "created": "2026-12-10T01:00:00Z",
        "ended": "2026-12-10T02:00:00Z",
        "analytics_file_id": "ART_analytics_001"
      }
    ]
  }
}
```

- **典型错误**：
  - 未查到任何历史记录：`status: false`、`msg: "no room found"`、`status_code: "NOT_FOUND"`（`pkg/controllers/room.go:117-119`）。

---

### 2.8 查录制列表：`POST /auth/recording/fetch`

- **用途**：按 `room_ids` 或单场会话 `room_sid` 分页查询云录制列表（`router.go:163`、`pkg/controllers/recording.go:45-66`、`pkg/models/recording_info.go:12-60`）。
- **请求体字段表**（`FetchRecordingsReq`，`plugnmeet_auth_recording.proto:12-19`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `room_ids` | `string[]` | 否 | 按房间 ID 列表过滤 | `plugnmeet_auth_recording.proto:13` |
| `room_sid` | `string` | 否 | 按单场会话 SID 精确过滤 | `plugnmeet_auth_recording.proto:15` |
| `from` | `uint32` | 否 | 分页偏移量，默认 `0` | `plugnmeet_auth_recording.proto:16` |
| `limit` | `uint32` | 否 | 每页条数；`<= 0` 默认 `20`，最大 `100` | `plugnmeet_auth_recording.proto:17`、`pkg/models/recording_info.go:13-17` |
| `order_by` | `string` | 否 | 排序方向：`DESC`（默认）或 `ASC` | `plugnmeet_auth_recording.proto:18`、`pkg/models/recording_info.go:18-20` |

- **最小可用请求示例**：

```json
{
  "room_ids": ["oa-mtg-20261210-001"],
  "from": 0,
  "limit": 20,
  "order_by": "DESC"
}
```

- **成功响应示例**（`FetchRecordingsRes`，`plugnmeet_auth_recording.proto:21-45`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS",
  "result": {
    "total_recordings": "1",
    "from": 0,
    "limit": 20,
    "order_by": "DESC",
    "recordings_list": [
      {
        "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765328400000",
        "room_id": "oa-mtg-20261210-001",
        "room_sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
        "file_path": "node_01/a1b2c3d4-e5f6-4789-abcd-1234567890ab/a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765328400000.mp4",
        "file_size": 42.56,
        "creation_time": "1765328410",
        "room_creation_time": "1765324800",
        "metadata": {
          "title": "项目周例会",
          "description": null,
          "subtitles": {},
          "extra_data": {
            "meeting-title": "项目周例会",
            "meeting-created": "2026-12-10T01:00:00Z",
            "meeting-ended": "2026-12-10T02:00:00Z"
          }
        }
      }
    ]
  }
}
```

- **典型错误**：
  - 未查到录制：`status: false`、`msg: "no recording found"`、`status_code: "NOT_FOUND"`（`pkg/controllers/recording.go:53-55`）。

---

### 2.9 查单条录制信息：`POST /auth/recording/info`

- **用途**：按 `record_id` 获取单条录制的详细信息及对应历史房间信息，用于归档核对（`router.go:164`；旧路由 `/auth/recording/recordingInfo` 已标记废弃，`router.go:169-170`）。
- **请求体字段表**（`RecordingInfoReq`，`plugnmeet_auth_recording.proto:47-49`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `record_id` | `string` | 是 | 录制唯一 ID | `plugnmeet_auth_recording.proto:48` |

- **最小可用请求示例**：

```json
{
  "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765328400000"
}
```

- **成功响应示例**（`RecordingInfoRes`，`plugnmeet_auth_recording.proto:51-57`、`pkg/models/recording_info.go:91-123`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS",
  "recording_info": {
    "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765328400000",
    "room_id": "oa-mtg-20261210-001",
    "room_sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "file_path": "node_01/a1b2c3d4-e5f6-4789-abcd-1234567890ab/a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765328400000.mp4",
    "file_size": 42.56,
    "creation_time": "1765328410",
    "room_creation_time": "1765324800",
    "metadata": {
      "title": "项目周例会",
      "subtitles": {},
      "extra_data": {}
    }
  },
  "room_info": {
    "room_title": "项目周例会",
    "room_id": "oa-mtg-20261210-001",
    "room_sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "joined_participants": "5",
    "webhook_url": "https://<oa-host>/api/plugnmeet/webhook",
    "created": "2026-12-10 01:00:00",
    "ended": "2026-12-10 02:00:00",
    "analytics_file_id": "ART_analytics_001"
  }
}
```

- **典型错误**：
  - 录制不存在：`status: false`、`msg: "recording not found"`、`status_code: "NOT_FOUND"`（`pkg/controllers/recording.go:77-79`）。

---

### 2.10 修改录制元数据：`POST /auth/recording/updateMetadata`

- **用途**：对单条录制做增量（patch）元数据更新，用于 OA 归档补充标题、摘要或扩展属性（`router.go:165`、`pkg/controllers/recording.go:87-102`、`pkg/models/recording_modify.go:181-308`）。
- **请求体字段表**（`UpdateRecordingMetadataReq` / `RecordingMetadata`，`plugnmeet_auth_recording.proto:80-83`、`plugnmeet_recording.proto:34-45`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `record_id` | `string` | 是 | 录制唯一 ID | `plugnmeet_auth_recording.proto:81` |
| `metadata` | `object` | 否 | 待更新的元数据（未传字段保持原值；传 `""` 可清空 `title`/`description` 或删除 `extra_data` 对应 key） | `plugnmeet_auth_recording.proto:82`、`pkg/models/recording_modify.go:209-288` |
| `metadata.title` | `string` | 否 | 录制标题 | `plugnmeet_recording.proto:40` |
| `metadata.description` | `string` | 否 | 录制说明 | `plugnmeet_recording.proto:41` |
| `metadata.subtitles` | `map<string, RecordingSubtitle>` | 否 | 字幕映射（key 为语言码，值为 `{label, url}`；空对象删除该语言字幕） | `plugnmeet_recording.proto:34-37, 43` |
| `metadata.extra_data` | `map<string, string>` | 否 | 扩展键值对（值为 `""` 时删除该 key） | `plugnmeet_recording.proto:44` |

- **最小可用请求示例**：

```json
{
  "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765328400000",
  "metadata": {
    "title": "项目周例会（归档版）",
    "description": "2026-12-10 会议全程录屏",
    "extra_data": {
      "oa_archive_no": "ARC-20261210-01"
    }
  }
}
```

- **成功响应示例**（`CommonResponse`，`pkg/controllers/recording.go:101`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS"
}
```

- **典型错误**：
  - 录制不存在：`status: false`、`msg: "recording not found"`、`status_code: "NOT_FOUND"`（`pkg/controllers/recording.go:95-97`）。

---

### 2.11 合并分段录制：`POST /auth/recording/mergeRecordings`

- **用途**：提交异步转码任务，将同一场会话或多条指定录制（至少 2 段）合并生成一条新录制；合并完成后会通过 Webhook 推送 `recording_proceeded`（`router.go:166`、`pkg/controllers/recording.go:105-117`、`pkg/models/recording_modify.go:310-456`）。
- **请求体字段表**（`MergeRecordingsReq`，`by_session` 与 `by_ids` 二选一必填，`plugnmeet_auth_recording.proto:91-119`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `by_session` | `object` | 二选一 | 按单个会话合并全部录制 | `plugnmeet_auth_recording.proto:108-115` |
| `by_session.room_sid` | `string` | 选 `by_session` 时必填 | 会话 SID | `plugnmeet_auth_recording.proto:93` |
| `by_session.exclude_recording_ids` | `string[]` | 否 | 合并时排除的 `record_id` 列表 | `plugnmeet_auth_recording.proto:95` |
| `by_ids` | `object` | 二选一 | 按指定 `record_id` 顺序合并（可跨会话，但须同属一个 `room_id`） | `plugnmeet_auth_recording.proto:108-117` |
| `by_ids.room_id` | `string` | 选 `by_ids` 时必填 | 所属房间 ID | `plugnmeet_auth_recording.proto:100` |
| `by_ids.recording_ids` | `string[]` | 选 `by_ids` 时必填 | 待合并录制 ID 列表，至少 2 项，按数组顺序拼接 | `plugnmeet_auth_recording.proto:104` |

- **最小可用请求示例**（按会话合并）：

```json
{
  "by_session": {
    "room_sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab"
  }
}
```

- **成功响应示例**（`CommonResponse`，`pkg/controllers/recording.go:116`）：

```json
{
  "status": true,
  "msg": "successfully registered new recording merging task",
  "status_code": "SUCCESS"
}
```

- **典型错误**：
  - 同一房间已有合并任务进行中（24 小时防重锁）：`status: false`、`status_code: "CONFLICT"`（`pkg/models/recording_modify.go:392-402, 449-451`）。
  - 符合条件的录制不足 2 段：`status: false`、`msg: "at least two recordings are required to merge"`、`status_code: "INVALID_PARAMETERS"`（`pkg/models/recording_modify.go:421-423`）。
  - 会话或录制不存在：`status: false`、`status_code: "ROOM_NOT_FOUND"` 或 `"NOT_FOUND"`（`pkg/models/recording_modify.go:330-345, 368-370`）。

---

### 2.12 删除录制：`POST /auth/recording/delete`

- **用途**：删除单条录制记录；若服务端开启 `recorder_info.enable_del_recording_backup`（示例默认 `true`），本地文件移入备份目录保留 72 小时（`del_recording_backup_duration` 默认 `72h`，`pkg/config/config.go:273-276`、`config_sample.yaml:205-210`），否则永久删除；数据库记录会立即移除（`router.go:167`、`pkg/controllers/recording.go:120-135`、`pkg/models/recording_delete.go:18-110`）。
- **请求体字段表**（`DeleteRecordingReq`，`plugnmeet_auth_recording.proto:59-61`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `record_id` | `string` | 是 | 要删除的录制 ID | `plugnmeet_auth_recording.proto:60` |

- **最小可用请求示例**：

```json
{
  "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765328400000"
}
```

- **成功响应示例**（`CommonResponse`，`pkg/controllers/recording.go:134`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS"
}
```

- **典型错误**：
  - 录制不存在：`status: false`、`msg: "recording not found"`、`status_code: "NOT_FOUND"`（`pkg/controllers/recording.go:128-130`）。

---

### 2.13 录制下载 token：`POST /auth/recording/getDownloadToken`

- **用途**：为指定录制生成短效下载 JWT（有效期由服务端 `recorder_info.token_validity` 控制，`config_sample.yaml:199` 默认 `30m`），避免直接暴露底层文件路径（`router.go:168`、`pkg/controllers/recording.go:138-159`、`pkg/models/recording_token.go:26-39`）。
- **请求体字段表**（`GetDownloadTokenReq`，`plugnmeet_auth_recording.proto:69-71`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `record_id` | `string` | 是 | 录制唯一 ID | `plugnmeet_auth_recording.proto:70` |

- **最小可用请求示例**：

```json
{
  "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765328400000"
}
```

- **成功响应示例**（`GetDownloadTokenRes`，`plugnmeet_auth_recording.proto:73-78`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "SUCCESS",
  "token": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.<payload>.<signature>"
}
```

- **典型错误**：
  - 录制不存在：`status: false`、`msg: "recording not found"`、`status_code: "NOT_FOUND"`（`pkg/controllers/recording.go:146-148`）。

---

### 2.14 录制下载：`GET /download/recording/:token`

- **用途**：使用 2.13 返回的下载 `token` 实际下载录制文件（同时支持 `HEAD`；不走 `API-KEY`/`HASH-SIGNATURE` 请求头，`router.go:127`、`pkg/controllers/recording.go:162-193`）。
- **路径参数表**：

| 参数名 | 位置 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|---|
| `token` | Path | `string` | 是 | 由 `POST /auth/recording/getDownloadToken` 返回的下载 JWT | `router.go:127`、`pkg/controllers/recording.go:163` |

- **最小可用请求示例**：

```bash
curl -L -o recording.mp4 "https://<meeting-host>/download/recording/<download-token>"
```

- **成功响应示例**：
  - 本地存储模式：HTTP `200`，响应头带 `Content-Type`（如 `video/mp4`）和 `Content-Disposition: attachment; filename=<file>.mp4`，响应体为二进制视频文件流（`pkg/controllers/recording.go:180-189`）。
  - 若部署启用了对象存储下载 Hook：HTTP `307 Temporary Redirect` 跳转至预签名地址，客户端跟随重定向即可（`pkg/controllers/recording.go:175-179`）。

- **典型错误**：
  - token 过期或签名无效：HTTP `401`，纯文本 `"token expired"` 或 JWT 校验错误信息（`pkg/models/recording_token.go:45-60`）。
  - 磁盘上文件已不存在：HTTP `404`（`pkg/models/recording_token.go:86-90`）。

---

### 2.15 查考勤分析：`POST /auth/analytics/fetch`

- **用途**：分页查询已生成的考勤分析文件列表，拿到 `file_id` 后再走 2.16 与 2.17 下载实际考勤 JSON（`router.go:174`、`pkg/controllers/analytics.go:65-85`、`pkg/models/analytics.go:198-295`）。
- **请求体字段表**（`FetchAnalyticsReq`，`plugnmeet_auth_analytics.proto:10-15`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `room_ids` | `string[]` | 否 | 按房间 ID 列表过滤 | `plugnmeet_auth_analytics.proto:11` |
| `from` | `uint32` | 否 | 分页偏移量，默认 `0` | `plugnmeet_auth_analytics.proto:12` |
| `limit` | `uint32` | 否 | 每页条数；`<= 0` 默认 `20`，最大 `100` | `plugnmeet_auth_analytics.proto:13`、`pkg/models/analytics.go:199-203` |
| `order_by` | `string` | 否 | 排序方向：`DESC`（默认）或 `ASC` | `plugnmeet_auth_analytics.proto:14`、`pkg/models/analytics.go:204-206` |

- **最小可用请求示例**：

```json
{
  "room_ids": ["oa-mtg-20261210-001"],
  "from": 0,
  "limit": 20,
  "order_by": "DESC"
}
```

- **成功响应示例**（`FetchAnalyticsRes`，`plugnmeet_auth_analytics.proto:17-38`；注意 `status_code` 未显式设置会输出 `"UNKNOWN_STATUS"`，`pkg/controllers/analytics.go:79-83`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "UNKNOWN_STATUS",
  "result": {
    "total_analytics": "1",
    "from": 0,
    "limit": 20,
    "order_by": "DESC",
    "analytics_list": [
      {
        "room_id": "oa-mtg-20261210-001",
        "file_id": "ART_analytics_001",
        "file_name": "a1b2c3d4-e5f6-4789-abcd-1234567890ab.json",
        "file_size": 4096,
        "creation_time": "1765328430"
      }
    ]
  }
}
```

- **典型错误**：
  - 未找到分析文件：`status: false`、`msg: "no artifact found"`、`status_code: "NOT_FOUND"`（`pkg/controllers/analytics.go:73-75`）。

---

### 2.16 考勤下载 token：`POST /auth/analytics/getDownloadToken`

- **用途**：按 `file_id` 生成考勤分析文件的下载 JWT（有效期由服务端 `artifacts_settings.token_validity` 控制，默认 `10m`，`pkg/config/config.go:346-348`、`pkg/models/artifact_handler.go:111-126`；`router.go:176`、`pkg/controllers/analytics.go:111-134`）。
- **请求体字段表**（`GetAnalyticsDownloadTokenReq`，`plugnmeet_auth_analytics.proto:50-52`）：

| 字段名 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|
| `file_id` | `string` | 是 | 分析文件 ID（来自 2.15 的 `file_id`、2.7 的 `analytics_file_id` 或 Webhook `analytics_proceeded` 的 `analytics.file_id`） | `plugnmeet_auth_analytics.proto:51` |

- **最小可用请求示例**：

```json
{
  "file_id": "ART_analytics_001"
}
```

- **成功响应示例**（`GetAnalyticsDownloadTokenRes`，`plugnmeet_auth_analytics.proto:54-59`；注意 `status_code` 未显式设置会输出 `"UNKNOWN_STATUS"`，`pkg/controllers/analytics.go:128-132`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "UNKNOWN_STATUS",
  "token": "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.<payload>.<signature>"
}
```

- **典型错误**：
  - 分析文件不存在：`status: false`、`msg: "artifact not found"`、`status_code: "NOT_FOUND"`（`pkg/controllers/analytics.go:122-124`）。

---

### 2.17 考勤下载：`GET /download/analytics/:token`

- **用途**：使用 2.16 返回的下载 `token` 下载考勤分析 JSON 文件，文件内包含每位参会人的进出时间戳与发言时长（`router.go:128`、`pkg/controllers/analytics.go:138-168`、`plugnmeet_analytics.proto:32-66`）。
- **路径参数表**：

| 参数名 | 位置 | 类型 | 必填 | 说明 | 来源 |
|---|---|---|---|---|---|
| `token` | Path | `string` | 是 | 由 `POST /auth/analytics/getDownloadToken` 返回的下载 JWT | `router.go:128`、`pkg/controllers/analytics.go:139` |

- **最小可用请求示例**：

```bash
curl -L -o analytics.json "https://<meeting-host>/download/analytics/<analytics-download-token>"
```

- **成功响应示例**（HTTP `200`，JSON 结构定义见 `AnalyticsResult`，`plugnmeet_analytics.proto:32-66, 75-143`、`pkg/models/analytics_export.go:155-280`）：

```json
{
  "room": {
    "room_id": "oa-mtg-20261210-001",
    "room_title": "项目周例会",
    "room_total_users": "2",
    "room_creation": "1765324800",
    "room_ended": "1765328400",
    "room_duration": "3600",
    "enabled_e2ee": false,
    "events": []
  },
  "users": [
    {
      "user_id": "user_1001",
      "name": "张三",
      "is_admin": true,
      "ex_user_id": "oa-emp-1001",
      "events": [
        {
          "name": "joined",
          "total": 1,
          "values": [{ "time": "1765324820000", "value": "1765324820000" }]
        },
        {
          "name": "left",
          "total": 1,
          "values": [{ "time": "1765328400000", "value": "1765328400000" }]
        },
        {
          "name": "talked_duration",
          "total": 420000,
          "values": []
        }
      ]
    }
  ]
}
```

> **考勤字段说明**：`users[].events[].name` 由枚举名去除 `ANALYTICS_EVENT_USER_` 前缀并转小写生成（`pkg/models/analytics_export.go:266-267`），常用考勤项：`joined`（进房毫秒时间戳）、`left`（离房毫秒时间戳；会议结束时仍在线的人员会自动补写结束时间 `pkg/models/analytics_export.go:89-153`）、`talked`（发言次数）、`talked_duration`（累计发言毫秒数，`plugnmeet_analytics.proto:117-118`）。

- **典型错误**：
  - token 过期或无效：HTTP `401`，纯文本 `"token expired"` 或 JWT 校验错误（`pkg/models/artifact_handler.go:155-173`）。

---

### 2.18 取客户端文件：`POST /auth/getClientFiles`

- **用途**：当 OA 自行渲染页面嵌入官方前端客户端时，获取当前服务端发布的 JS/CSS 静态资源文件名列表及静态资源前缀（`router.go:148`、`pkg/controllers/file.go:314-342`）。
- **请求体字段表**：无入参，请求体发送 `{}` 并对 `{}` 计算 `HASH-SIGNATURE`。
- **最小可用请求示例**：

```json
{}
```

- **成功响应示例**（`GetClientFilesRes`，`plugnmeet_auth_room.proto:112-121`；`css`/`js` 已废弃请优先使用 `css_files`/`js_files`；`status_code` 未显式设置会输出 `"UNKNOWN_STATUS"`，`pkg/controllers/file.go:333-341`）：

```json
{
  "status": true,
  "msg": "success",
  "status_code": "UNKNOWN_STATUS",
  "css": ["main.abc123.css"],
  "js": ["runtime.abc123.js", "main.def456.js"],
  "css_files": ["main.abc123.css"],
  "js_files": ["runtime.abc123.js", "main.def456.js"],
  "static_assets_path": "https://<meeting-host>/assets"
}
```

- **典型错误**：
  - 鉴权失败（缺少或错误 `API-KEY` / `HASH-SIGNATURE`）：HTTP `401`，`status: false`、`status_code: "INVALID_TOKEN_OR_SIGNATURE"`（`pkg/controllers/auth.go:54-88`）。

---

## 3. Webhook（我们推给 OA）

### 3.1 接收端要求、投递规则与验签

1. **端点要求**：
   - OA 提供一个可被 plugNMeet 服务端访问的 **HTTPS `POST`** 端点，接收 `Content-Type: application/json`，并在业务受理后尽快返回 HTTP `2xx`（`plugnmeet-protocol/webhook/notifier.go:137-159`）。
2. **地址配置与双端投递**：
   - 支持两处配置：① 服务端全局 `config.yaml` 的 `client.webhook_conf.url`；② 建房请求中的 `metadata.webhook_url`。**当两处同时配置时，两处地址都会收到推送**（`pkg/helpers/webhook_notifier.go:179-191, 290-300`）。
   - 前提条件：服务端 `config.yaml` 必须开启 `client.webhook_conf.enable: true`；使用每场 `metadata.webhook_url` 还必须开启 `client.webhook_conf.enable_for_per_meeting: true`（`config_sample.yaml:23-30`、`pkg/helpers/webhook_notifier.go:170-191`）。
3. **签名校验（必做，已有明确源码实现）**：
   - 发送端使用与 LiveKit 相同的 **HS256 JWT + 请求体 SHA-256** 机制（`plugnmeet-protocol/webhook/notifier.go:23-26, 125-144`、`plugnmeet-protocol/webhook/verify.go:18-42`）：
     - 签名 JWT 同时放在 **`Authorization`** 与 **`Hash-Token`** 两个请求头中（两者值完全相同，**均为裸 JWT 字符串，不带 `Bearer ` 前缀**，`notifier.go:142-143`）。
     - **OA 端验签四步**：
       1. 读取请求头 `Authorization`（或 `Hash-Token`）中的 JWT 字符串。
       2. 使用 API Secret 按 **HS256** 校验 JWT 签名（`verify.go:19-28`）。
       3. 校验标准声明：`iss` 必须等于 `<api-key>`，且当前时间未超过 `exp`（发送端签发有效期固定为 **5 分钟**，`notifier.go:129`、`verify.go:30-32`）。
       4. 对**原始 HTTP 请求体字节流**计算 SHA-256 并做标准 Base64 编码，与 JWT payload 中的 `sha256` 字段做常量时间比对（`verify.go:34-39`）。
4. **幂等去重与重试**：
   - 发送端使用 `retryablehttp`，失败最多重试 **2 次**（`pkg/helpers/webhook_notifier.go:127, 306`）。
   - 每条推送都包含唯一事件 ID `id`（UUID）和时间戳 `created_at`（Unix 秒，`notifier.go:112-117`）。OA 接收端须以 `id`（或 `event + room.sid + record_id`）做幂等去重。
5. **序列化与事件名大小写（关键避坑点）**：
   - Webhook 序列化使用 `protojson.MarshalOptions{EmitUnpopulated: false, UseProtoNames: true}`（`notifier.go:28-31`），字段名为 **snake_case**（如 `created_at`，非 `createdAt`），空字段不输出。
   - **发送前会强制将 `event` 转全小写**：`event.Event = new(strings.ToLower(event.GetEvent()))`（`notifier.go:109-110`）。因此录制/推流类任务枚举在 JSON 中实际收到的都是**全小写**（如 `recording_proceeded`、`start_recording`），OA 路由分发请统一按小写匹配。

### 3.2 事件总览表

公共外层结构为 `CommonNotifyEvent`（`plugnmeet_common.proto:10-49`）：必含 `event`、`id`、`created_at`、`room`（含 `room_id`、`sid`）。

| 事件名（实际 JSON `event` 值） | 来源 / 对应枚举 | 触发时机 | OA 处理建议 |
|---|---|---|---|
| `room_created` | plugNMeet 服务端 | `POST /auth/room/create` 建房成功（必发） | 记录会话创建 |
| `room_started` | LiveKit 转发 | 首位参会人进入媒体房（无人入会则不发） | 标记会议已实际开始 |
| `room_finished` | LiveKit 转发 | 媒体房关闭（若无人入会过则不发；另有服务端 `session_ended` 见 3.3.3 说明） | 标记媒体会议结束 |
| `participant_joined` | LiveKit 转发 | 参会人进入房间 | 实时签到 / 在线人数更新 |
| `participant_left` | LiveKit 转发 | 参会人离开房间 | 离会同步 |
| `analytics_proceeded` | plugNMeet 服务端 | 会议结束后考勤分析 JSON 生成并入库 | 调 2.16 + 2.17 拉取考勤报告 |
| `start_recording` | Recorder (`START_RECORDING`) | 云录制已启动 | 标记“录制中” |
| `end_recording` | Recorder (`END_RECORDING`) | 录制停止（尚未转码入库，**不可下载**） | 状态同步（可选） |
| `recording_proceeded` | Recorder (`RECORDING_PROCEEDED`) | **云录制已转码入库、文件可下载** | **“云录制完成”信号**，调 2.8/2.13/2.14 归档 |
| `recording_transcoding_finished` | Recorder (`RECORDING_TRANSCODING_FINISHED`) | 转码/合并任务结束，服务端释放合并锁并记日志 | 可忽略或仅记日志 |
| `start_rtmp` | Recorder (`START_RTMP`) | RTMP 对外推流已启动 | 标记“推流中” |
| `end_rtmp` | Recorder (`END_RTMP`) | RTMP 对外推流已停止 | 标记“推流结束” |

> **不会收到**：`STOP_RECORDING`、`STOP_RTMP`、`STOP` 仅是服务端下发给 recorder 的控制指令（`plugnmeet_recorder.proto:62-75`、`plugNMeet-recorder/pkg/controllers/recorder_end.go:31-38, 87-93`），recorder 不会以此事件名回调，**Webhook 不会推送这三项**。

---

### 3.3 逐个事件说明与 Payload 示例

#### 3.3.1 `room_created`
- **触发时机**：`CreateRoom` 建房成功写入 NATS 后立即异步发送（`pkg/models/room_create.go:142-143, 430-449`）。
- **事件名**：`room_created`
- **Payload 字段**：`event`、`id`、`created_at`、`room`（`room_id`、`sid`、`creation_time`、`metadata`、`empty_timeout`、`max_participants`，`plugnmeet_common.proto:10-32`）。
- **Payload 示例**：

```json
{
  "event": "room_created",
  "id": "550e8400-e29b-41d4-a716-446655440001",
  "created_at": "1765324800",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001",
    "empty_timeout": 1800,
    "max_participants": 100,
    "creation_time": "1765324800",
    "metadata": "{\"room_title\":\"项目周例会\",\"extra_data\":{\"oa_type\":\"meeting\"}}"
  }
}
```

#### 3.3.2 `room_started`
- **触发时机**：首个参会人进入 LiveKit 媒体房时由 LiveKit 回调并经服务端补全 `sid`/`metadata` 后转发（`pkg/models/webhook.go:71-72`、`pkg/models/webhook_room.go:12-94`）。
- **事件名**：`room_started`
- **Payload 字段**：`event`、`id`、`created_at`、`room`（含 `sid`、`room_id`、`empty_timeout`、`max_participants`、`creation_time`、`metadata`、`num_participants`，`plugnmeet-protocol/utils/common.go:28-46`）。
- **Payload 示例**：

```json
{
  "event": "room_started",
  "id": "EV_lk_room_started_01",
  "created_at": "1765324820",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001",
    "empty_timeout": 1800,
    "max_participants": 100,
    "creation_time": "1765324820",
    "metadata": "{\"room_title\":\"项目周例会\",...}",
    "num_participants": 1
  }
}
```

#### 3.3.3 `room_finished`
- **触发时机**：LiveKit 媒体房关闭（全员离开超时或调用 `endRoom` 销毁）时转发（`pkg/models/webhook.go:73-74`、`pkg/models/webhook_room.go:96-159`）。
- **事件名**：`room_finished`
- **Payload 字段**：`event`、`id`、`created_at`、`room`（`plugnmeet_common.proto:10-32`）。
- **补充说明**：若某场会议建房后**始终无人进入**便被 `endRoom` 或空房超时清理，LiveKit 不会发 `room_finished`，但 plugNMeet 服务端在结束清理流程中必发 `session_ended`（`pkg/models/room_end.go:149, 270-286`）。OA 若需可靠闭环空房结束状态，建议同时处理 `session_ended`（其 `room` 含 `room_id`、`sid`、`metadata`、`creation_time`）。
- **Payload 示例**：

```json
{
  "event": "room_finished",
  "id": "EV_lk_room_finished_01",
  "created_at": "1765328400",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001",
    "empty_timeout": 1800,
    "max_participants": 100,
    "creation_time": "1765324820",
    "metadata": "{\"room_title\":\"项目周例会\",...}"
  }
}
```

#### 3.3.4 `participant_joined`
- **触发时机**：参会人实际加入 LiveKit 媒体房时转发；混合原生双身（`*-native`）会被服务端过滤不重复推送（`pkg/models/webhook.go:76-81`、`pkg/models/webhook_user.go:13-66`）。
- **事件名**：`participant_joined`
- **Payload 字段**：`event`、`id`、`created_at`、`room`、`participant`（`livekit.ParticipantInfo`：含 `sid`、`identity` 即 `user_id`、`name`、`state`、`metadata`、`joined_at`，`plugnmeet_common.proto:13`、`plugnmeet-protocol/utils/common.go:41`）。
- **Payload 示例**：

```json
{
  "event": "participant_joined",
  "id": "EV_lk_part_joined_01",
  "created_at": "1765324822",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001",
    "empty_timeout": 1800,
    "max_participants": 100,
    "creation_time": "1765324820",
    "metadata": "{\"room_title\":\"项目周例会\",...}"
  },
  "participant": {
    "sid": "PA_abc123",
    "identity": "user_1001",
    "state": "ACTIVE",
    "name": "张三",
    "joined_at": "1765324820"
  }
}
```

#### 3.3.5 `participant_left`
- **触发时机**：参会人离开 LiveKit 媒体房时转发；同样跳过混合原生双身（`pkg/models/webhook.go:82-87`、`pkg/models/webhook_user.go:68-111`）。
- **事件名**：`participant_left`
- **Payload 字段**：`event`、`id`、`created_at`、`room`、`participant`（`plugnmeet_common.proto:13`）。
- **Payload 示例**：

```json
{
  "event": "participant_left",
  "id": "EV_lk_part_left_01",
  "created_at": "1765328390",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001",
    "empty_timeout": 1800,
    "max_participants": 100,
    "creation_time": "1765324820",
    "metadata": "{\"room_title\":\"项目周例会\",...}"
  },
  "participant": {
    "sid": "PA_abc123",
    "identity": "user_1001",
    "state": "DISCONNECTED",
    "name": "张三",
    "joined_at": "1765324820"
  }
}
```

#### 3.3.6 `analytics_proceeded`
- **触发时机**：会议结束并完成考勤分析 JSON 导出与入库后发送（前提：全局 `analytics_settings.enabled: true` 且建房时 `enable_analytics: true`，`pkg/models/analytics_export.go:27-30, 67-75, 329-347`）。
- **事件名**：`analytics_proceeded`
- **Payload 字段**：`event`、`id`、`created_at`、`room`（`room_id`、`sid`）、`analytics.file_id`（`plugnmeet_common.proto:17, 47-49`）。OA 收到后可直接拿 `analytics.file_id` 调 2.16 与 2.17 下载考勤 JSON。
- **Payload 示例**：

```json
{
  "event": "analytics_proceeded",
  "id": "550e8400-e29b-41d4-a716-446655440006",
  "created_at": "1765328430",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001"
  },
  "analytics": {
    "file_id": "ART_analytics_001"
  }
}
```

#### 3.3.7 `start_recording`（对应枚举 `START_RECORDING`）
- **触发时机**：Recorder 机器人成功进房并开始云录制后回调服务端并转发（`pkg/models/recording.go:69-70, 107-137`、`plugnmeet-protocol/webhook/notifier.go:110`）。
- **事件名**：`start_recording`
- **Payload 字段**：`event`、`id`、`created_at`、`room`（`room_id`、`sid`）、`recording_info`（`record_id`、`recorder_id`、`recorder_msg`、`file_path`、`file_size`，`plugnmeet_common.proto:14, 34-40`）。
- **Payload 示例**：

```json
{
  "event": "start_recording",
  "id": "550e8400-e29b-41d4-a716-446655440007",
  "created_at": "1765324830",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001"
  },
  "recording_info": {
    "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765324830000",
    "recorder_id": "node_01",
    "recorder_msg": "success",
    "file_path": "",
    "file_size": 0
  }
}
```

#### 3.3.8 `end_recording`（对应枚举 `END_RECORDING`）
- **触发时机**：云录制停止抓取时发送；此时原始录制文件仍在转码处理中，**尚未入库、不可下载**（`pkg/models/recording.go:72-73, 107-137`）。
- **事件名**：`end_recording`
- **Payload 字段**：同 3.3.7。
- **Payload 示例**：

```json
{
  "event": "end_recording",
  "id": "550e8400-e29b-41d4-a716-446655440008",
  "created_at": "1765328395",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001"
  },
  "recording_info": {
    "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765324830000",
    "recorder_id": "node_01",
    "recorder_msg": "success",
    "file_path": "",
    "file_size": 0
  }
}
```

#### 3.3.9 `recording_proceeded`（对应枚举 `RECORDING_PROCEEDED`）
- **触发时机**：录制（或合并分段录制）转码完成、**已写入数据库并生成文件，立即可下载**时发送——**这是 OA 判定“云录制完成”并触发归档下载的唯一可靠信号**（`pkg/models/recording.go:81-87, 127-130`；即使房间已清理，服务端也会通过 `ForceToPutInQueue` 从 DB 查回 `webhook_url` 完成投递，`pkg/helpers/webhook_notifier.go:281-309`）。
- **事件名**：`recording_proceeded`
- **Payload 字段**：`event`、`id`、`created_at`、`room`（`room_id`、`sid`）、`recording_info`（含有效 `record_id`、`file_path`、`file_size`（MB））。
- **Payload 示例**：

```json
{
  "event": "recording_proceeded",
  "id": "550e8400-e29b-41d4-a716-446655440009",
  "created_at": "1765328425",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001"
  },
  "recording_info": {
    "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765324830000",
    "recorder_id": "node_01",
    "recorder_msg": "success",
    "file_path": "node_01/a1b2c3d4-e5f6-4789-abcd-1234567890ab/a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765324830000.mp4",
    "file_size": 42.56
  }
}
```

#### 3.3.10 `recording_transcoding_finished`（对应枚举 `RECORDING_TRANSCODING_FINISHED`）
- **触发时机**：转码/合并任务在 transcoder 结束时回调，服务端仅用于释放合并锁和记日志（`pkg/models/recording.go:88-105`），不会写入新录制记录。**OA 可直接忽略或仅记日志**（请勿用它替代 `recording_proceeded`）。
- **事件名**：`recording_transcoding_finished`
- **Payload 字段**：同 3.3.7。
- **Payload 示例**：

```json
{
  "event": "recording_transcoding_finished",
  "id": "550e8400-e29b-41d4-a716-446655440010",
  "created_at": "1765328426",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001"
  },
  "recording_info": {
    "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765324830000",
    "recorder_id": "node_01",
    "recorder_msg": "success",
    "file_path": "",
    "file_size": 0
  }
}
```

#### 3.3.11 `start_rtmp`（对应枚举 `START_RTMP`）
- **触发时机**：RTMP 对外推流启动成功时发送（`pkg/models/recording.go:75-76, 107-137`）。
- **事件名**：`start_rtmp`
- **Payload 字段**：同 3.3.7。
- **Payload 示例**：

```json
{
  "event": "start_rtmp",
  "id": "550e8400-e29b-41d4-a716-446655440011",
  "created_at": "1765324840",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001"
  },
  "recording_info": {
    "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765324840000",
    "recorder_id": "node_01",
    "recorder_msg": "success",
    "file_path": "",
    "file_size": 0
  }
}
```

#### 3.3.12 `end_rtmp`（对应枚举 `END_RTMP`）
- **触发时机**：RTMP 对外推流停止时发送（`pkg/models/recording.go:78-79, 107-137`）。
- **事件名**：`end_rtmp`
- **Payload 字段**：同 3.3.7。
- **Payload 示例**：

```json
{
  "event": "end_rtmp",
  "id": "550e8400-e29b-41d4-a716-446655440012",
  "created_at": "1765328380",
  "room": {
    "sid": "a1b2c3d4-e5f6-4789-abcd-1234567890ab",
    "room_id": "oa-mtg-20261210-001"
  },
  "recording_info": {
    "record_id": "a1b2c3d4-e5f6-4789-abcd-1234567890ab-1765324840000",
    "recorder_id": "node_01",
    "recorder_msg": "success",
    "file_path": "",
    "file_size": 0
  }
}
```

---

## 4. OA 侧需提供的接口（会中邀请，我们调 OA）

会中任意参会人点击“邀请参会者”时，由会议扩展服务 `plugnmeet-oa-ext` 代为调用 OA 后端以下 2 个接口。会议前端不直接接触 OA 后端，保持两套系统解耦。

- **出向鉴权约定**：`plugnmeet-oa-ext` 调用 OA 时，统一附带双方约定的自定义请求头（默认 `X-OA-Ext-Token: <共享密钥>`，可在 `config/oa-ext-config.yaml` 中按 OA 实际要求调整名称与值），建议 OA 侧同时限制来源 IP 为会议服务器内网 IP。
- **超时要求**：建议 OA 侧接口在 `2s` 内响应，服务端调用超时时间为 `5s`。

---

### 4.1 组织架构 / 人员查询接口：`GET {org_api_url}`

- **用途**：会中打开“邀请参会者”弹窗、输入关键词搜索或切换部门时，由 `plugnmeet-oa-ext` 调用本接口获取可选参会人列表。
- **Query 入参**：

| 参数名 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `operator_user_id` | `string` | 否 | 当前在会场内发起选人的用户 ID（来自会议 JWT，供 OA 侧按组织可见范围做数据权限过滤） |
| `dept_id` | `string` | 否 | 部门 ID（按部门查询时传入，为空表示默认列表或全量搜索） |
| `keyword` | `string` | 否 | 搜索关键词（姓名、工号或部门名） |

- **推荐响应示例**（HTTP `200`，`Content-Type: application/json`）：

```json
{
  "status": true,
  "msg": "success",
  "departments": [
    {
      "dept_id": "d_01",
      "name": "信息中心",
      "parent_id": "0"
    }
  ],
  "users": [
    {
      "user_id": "emp_1002",
      "name": "李四",
      "department": "信息中心",
      "avatar": "https://<oa-host>/avatar/1002.png"
    },
    {
      "user_id": "emp_1003",
      "name": "王五",
      "department": "综合办公室"
    }
  ]
}
```

> **兼容性说明**：为减少 OA 现有接口改造成本，扩展服务同时兼容以下常见 JSON 包装与字段命名：
> - 列表容器支持顶层 `users`、`data.users`、`data`（数组）或 `list`；
> - 人员字段支持 `user_id`/`userId`/`id`、`name`/`user_name`/`userName`、`department`/`dept_name`/`deptName`、`avatar`/`profile_pic`/`profilePic`；
> - `user_id` 请保持与调用 `2.3 /auth/room/getJoinToken` 时传入的 `user_info.user_id`（或 `ex_user_id`）一致，以便自动识别并置灰已在会人员。

---

### 4.2 会中邀请通知回调接口：`POST {invite_hook_url}`

- **用途**：会中参会人选中人员并点击“发送邀请”后，`plugnmeet-oa-ext` 校验操作者在线状态、**自动过滤掉已在会内的人员**，随后向建会时传入的 `invite_hook_url`（或默认配置回调地址）推送待通知名单。
- **关键约定（不预发 `access_token`）**：
  - 本回调**不携带会议 `access_token`**，原因：① 入会 token 默认 10 分钟有效，参会人稍晚点击或刷新页面会直接失效；② 避免通知链接被转发冒充身份；③ 防止重复签发把已在会人员踢下线。
  - **OA 正确处理方式**：收到回调后，向 `invitees` 发送 OA 站内/移动端通知，通知内附 **OA 自身的入会中转链接**（例如 `https://<oa-host>/meeting/join?room_id=oa-mtg-20261211-001`）；被邀请人点击后，由 OA 后端校验 OA 登录态，**现场调用 `2.3 POST /auth/room/getJoinToken`** 签发新 token，再重定向至 `https://<会议地址>/?access_token=<token>`。
- **请求体字段表**：

| 字段名 | 类型 | 说明 |
|---|---|---|
| `room_id` | `string` | 会议房间 ID（后续调 `2.3 getJoinToken` 时使用） |
| `room_sid` | `string` | 本次活跃会话 SID |
| `oa_meeting_id` | `string` | 建会 `2.0` 时传入的 OA 会议主键 ID（若未传则为空） |
| `room_title` | `string` | 会议标题（用于拼装 OA 通知文案） |
| `inviter` | `object` | 邀请发起人信息：`user_id`、`ex_user_id`、`name` |
| `invitees` | `array` | 待通知的被邀请人列表（已过滤已在会人员并去重），每项含 `user_id`、`name`、`department` |
| `invited_at` | `int64` | 邀请触发的 Unix 秒级时间戳 |

- **请求体示例**：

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
    {
      "user_id": "emp_1002",
      "name": "李四",
      "department": "信息中心"
    }
  ],
  "invited_at": 1765422000
}
```

- **OA 响应约定**：处理成功返回 HTTP `200` 与 `{"status": true, "msg": "ok"}`；若返回非 `2xx` 或 `{"status": false, "msg": "..."}`，会议前端会向发起邀请的用户展示失败提示。

---

## 附录 A：关键字段速查

| 所属消息 | 字段 | 类型 | 一句话说明 | 来源（`plugnmeet-protocol` v1.6.3） |
|---|---|---|---|---|
| `RoomMetadata` | `room_title` | `string` | 会议标题（必填） | `plugnmeet_create_room.proto:26` |
| `RoomMetadata` | `welcome_message` | `string` | 进房欢迎语 | `plugnmeet_create_room.proto:27` |
| `RoomMetadata` | `webhook_url` | `string` | 单场会议 Webhook 地址（合法 URI） | `plugnmeet_create_room.proto:36` |
| `RoomMetadata` | `logout_url` | `string` | 退会跳转地址（合法 URI） | `plugnmeet_create_room.proto:38` |
| `RoomMetadata` | `room_features` | `RoomCreateFeatures` | 房间功能集合（必填） | `plugnmeet_create_room.proto:39` |
| `RoomMetadata` | `default_lock_settings` | `LockSettings` | 普通参会人默认锁设置（默认锁屏幕共享、白板、共享记事本） | `plugnmeet_create_room.proto:40`、`utils/default_variables.go:112-116` |
| `RoomMetadata` | `extra_data` | `map<string,string>` | 自定义业务透传键值对 | `plugnmeet_create_room.proto:48` |
| `RoomCreateFeatures` | `allow_webcams` | `bool` | 允许摄像头（默认 `true`） | `plugnmeet_create_room.proto:52` |
| `RoomCreateFeatures` | `mute_on_start` | `bool` | 入会默认静音（默认 `false`） | `plugnmeet_create_room.proto:53` |
| `RoomCreateFeatures` | `allow_screen_share` | `bool` | 允许共享屏幕（默认 `true`） | `plugnmeet_create_room.proto:54` |
| `RoomCreateFeatures` | `admin_only_webcams` | `bool` | 仅主持人可开摄像头（默认 `false`） | `plugnmeet_create_room.proto:59` |
| `RoomCreateFeatures` | `room_duration` | `uint64` | 房间最长持续时间（分钟） | `plugnmeet_create_room.proto:60` |
| `RoomCreateFeatures` | `enable_analytics` | `bool` | 生成考勤分析报告（默认 `true`） | `plugnmeet_create_room.proto:61` |
| `RoomCreateFeatures` | `auto_gen_user_id` | `bool` | 服务端忽略入参自动生成随机 `user_id`（默认 `false`） | `plugnmeet_create_room.proto:65`、`utils/create_room.go:83-86` |
| `RoomCreateFeatures` | `waiting_room_features` | `WaitingRoomFeatures` | 等候室开关 `is_active`（默认 `false`）与提示语 `waiting_room_msg` | `plugnmeet_create_room.proto:71, 143-146` |
| `RoomCreateFeatures` | `external_broadcasting_features` | `ExternalBroadcastingFeatures` | 对外推流总开关 `is_allow` 与 `is_allow_rtmp`（默认 `true`） | `plugnmeet_create_room.proto:79, 183-187` |
| `RecordingFeatures` | `is_allow` | `bool` | 录制功能总开关（为 `false` 会重置全部录制子项，默认 `true`） | `plugnmeet_create_room.proto:190`、`utils/create_room.go:59-61` |
| `RecordingFeatures` | `is_allow_cloud` | `bool` | 允许云录制（默认 `true`） | `plugnmeet_create_room.proto:191` |
| `RecordingFeatures` | `enable_auto_cloud_recording` | `bool` | 进房自动启动云录制（默认 `false`） | `plugnmeet_create_room.proto:192` |
| `RecordingFeatures` | `is_allow_local` | `bool` | 允许浏览器本地录制（默认 `true`） | `plugnmeet_create_room.proto:193` |
| `RecordingFeatures` | `only_record_admin_webcams` | `bool` | 仅录制主持人画面（默认 `false`） | `plugnmeet_create_room.proto:194` |
| `GenerateTokenReq` | `room_id` | `string` | 目标房间 ID（匹配 `^[a-zA-Z0-9-_]+$`） | `plugnmeet_gen_token.proto:12-16` |
| `UserInfo` | `name` | `string` | 显示名称（必填） | `plugnmeet_gen_token.proto:21` |
| `UserInfo` | `user_id` | `string` | 参会人唯一 ID（匹配 `^[a-zA-Z0-9-_]+$`） | `plugnmeet_gen_token.proto:22` |
| `UserInfo` | `is_admin` | `bool` | 是否主持人/管理员 | `plugnmeet_gen_token.proto:23` |
| `UserInfo` | `is_hidden` | `bool` | 是否隐藏身份 | `plugnmeet_gen_token.proto:24` |
| `UserInfo` | `client_type` | `ClientType` | `WEB`（默认）或 `HYBRID_WEB`（原生壳 WebView） | `plugnmeet_gen_token.proto:26`、`plugnmeet_nats_msg.proto:105-108` |
| `UserMetadata` | `ex_user_id` | `string` | 外部系统用户 ID（空则默认回填 `user_id`） | `plugnmeet_gen_token.proto:53` |
| `UserMetadata` | `lock_settings` | `LockSettings` | 单用户定制锁配置 | `plugnmeet_gen_token.proto:43` |
| `UserMetadata` | `extra_data` | `map<string,string>` | 用户扩展键值对 | `plugnmeet_gen_token.proto:51` |

---

## 附录 B：已知限制与联调注意事项

1. **建房 500 缺陷已修复**：本文档基于服务端分支 `fix/createroom-nil-pointer`（基于 `v2.5.7`），已通过本地只读 `setDefaultRoomSettings` 替代 `utils.SetDefaultRoomSettings`（`pkg/models/room_create.go:203, 267-306`）并在启动时归一化 `MaxNumBreakoutRooms`（`pkg/config/config.go:231-234`），支持持续重复建房。注：上游原生 `v2.5.7` 存在每进程仅首次建房成功、后续建房全 500 的缺陷（根因在 `plugnmeet-protocol@v1.6.3` `utils/create_room.go:182-223`，panic 发生在第 216 行），OA 侧无需规避，本部署基线已修复。
2. **各类 Token 有效期（均为服务端 `config.yaml` 可配，禁止提前预签）**：
   - 入会 token：`client.token_validity`，代码默认 **`10m`**（`pkg/config/config.go:202-204`）。
   - 录制下载 token：`recorder_info.token_validity`，示例默认 **`30m`**（`config_sample.yaml:199`、`pkg/models/recording_token.go:38`）。
   - 考勤下载 token：`artifacts_settings.token_validity`，代码默认 **`10m`**（`pkg/config/config.go:346-348`、`pkg/models/artifact_handler.go:121`）。
3. **`fetchPastRooms` 有限历史**：接口仅分页查询服务端数据库 `is_running = 0` 的会话记录且单次 `limit` 上限为 `100`（`pkg/models/room_info.go:158-160`、`pkg/services/db/room_info.go:84-105`），不要当作 OA 永久会议档案库，会议归档与考勤/录制元信息请落在 OA 自有库中。
4. **入会链接与跳过设备页（Landing Page）**：
   - 标准入会 URL 格式为 `https://<会议地址>/?access_token=<token>`（`plugNMeet-client@v2.5.6` `src/helpers/utils.ts:288`、`src/login.html:678`）。
   - 若需隐藏入会前麦克风/摄像头确认页（`disableLandingPage: true`），需使用客户端 beta/main 版本（`plugNMeet-client@main` `src/assets/config_sample.js:81`，`v2.5.6` 无此开关）；且当房间开启等候室或用户 `waitForApproval=true` 时，客户端仍会强制弹出 landing 页（`plugNMeet-client@main` `src/components/landing/index.tsx:70-82`）。

---

## 待确认清单

以下信息无法从开源仓库源码中唯一确定，需对接联调前由部署运维侧核对实际生产 `config.yaml` 后同步给 OA：

1. **生产环境实际 Token 有效期**：`config.yaml` 中 `client.token_validity`、`recorder_info.token_validity`、`artifacts_settings.token_validity` 是否保持默认值（`10m` / `30m` / `10m`）还是已另行调整。
2. **Webhook 服务端开关状态**：生产 `config.yaml` 中 `client.webhook_conf.enable`、`enable_for_per_meeting` 是否均已置为 `true`，以及是否同时配置了全局 `client.webhook_conf.url`（若同时配置，OA 需明确是否会造成双端重复接收）。
3. **删除录制备份与保留时长**：生产 `config.yaml` 中 `recorder_info.enable_del_recording_backup` 与 `del_recording_backup_duration` 是否保持默认 `true` / `72h`。
4. **下载端点是否接入外部存储 Hook**：生产环境是否启用了 `hooks` 下载脚本；若启用，`/download/recording/:token` 与 `/download/analytics/:token` 将返回 HTTP `307` 重定向至外部对象存储 URL，OA 后端下载客户端需开启跟随重定向并放通目标存储域名。
5. **历史房间数据保留策略**：`plugNMeet-server` 源码本身未内置定时清理历史房间表记录的逻辑，需确认运维侧是否有外部数据库归档/清理任务以及保留周期。
6. **扩展服务 OA 对接参数确认**：联调前需双方确认 `plugnmeet/config/oa-ext-config.yaml` 中的 `oa.org_api_url`、`oa.default_invite_hook_url`、`oa.allowed_hook_hosts`（SSRF 白名单）、出向鉴权头 `auth_header_name`/`auth_header_value`，以及 OA 后端对会议 Nginx 443 证书的信任配置。
