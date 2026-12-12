# plugnmeet-oa-ext

面向 OA 对接的轻量 Go 扩展服务，独立容器部署在 Nginx 443 之后，**零侵入 `plugnmeet-server` 源码**。

## 提供的接口（均经 Nginx 443 访问）

| 路径 | 调用方 | 鉴权方式 | 说明 |
|---|---|---|---|
| `POST /ext/oa/meeting/create` | OA 后端 | `API-KEY` + `HASH-SIGNATURE` (HMAC-SHA256) | 即时建会 + 登记 `invite_hook_url` 到 Redis + 签发发起人 token |
| `GET /ext/client/org/tree` | 会议前端 | `Authorization: Bearer <会议JWT>` | 代理拉取 OA 组织架构/人员列表，自动标记 `in_room` |
| `POST /ext/client/meeting/invite` | 会议前端 | `Authorization: Bearer <会议JWT>` | 所有人可用；过滤已在会人员，回调 OA 推送邀请通知（不传 token） |
| `GET /ext/healthz` | 健康检查 | 无 | 返回 `{"status":true,"msg":"ok"}` |

## 对接文档

- 精简速查版（即时建会 + 会中邀请 + 动态 `?jgbh=`）：[docs/OA-QuickStart-API.md](./docs/OA-QuickStart-API.md)
- 完整版（含原生 18 个接口、录制、考勤与 12 类 Webhook）：[docs/plugnmeet-OA-API.md](./docs/plugnmeet-OA-API.md)

## 配置与运行

复制 [config.example.yaml](./config.example.yaml) 为 `config.yaml`，按实际环境修改 `plugnmeet.*` 与 `oa.*` 后运行：

```bash
# 本地运行
go run ./cmd/server -config ./config.yaml

# 或使用 Docker 镜像（由 GitHub Actions 自动构建至 GHCR）
docker pull ghcr.io/xiaoguan521/plugnmeet-oa-ext:latest
docker run -d --name plugnmeet-oa-ext \
  -v $(pwd)/config.yaml:/app/config.yaml:ro \
  ghcr.io/xiaoguan521/plugnmeet-oa-ext:latest
```

## OA 后端建会联调 cURL 示例

```bash
HOST="https://<meeting-host>"
API_KEY="<api-key>"
SECRET="<api-secret>"
BODY='{"room_id":"oa-mtg-20261211-001","oa_meeting_id":"MTG_001","room_title":"项目紧急评审会","webhook_url":"https://oa.example.com/api/pnm/events","invite_hook_url":"https://oa.example.com/api/pnm/invite-notify","host":{"user_id":"emp_1001","name":"张三"}}'

SIG=$(printf '%s' "$BODY" | openssl dgst -sha256 -hmac "$SECRET" | awk '{print $NF}')

curl -X POST "${HOST}/ext/oa/meeting/create" \
  -H "Content-Type: application/json" \
  -H "API-KEY: ${API_KEY}" \
  -H "HASH-SIGNATURE: ${SIG}" \
  -d "$BODY"
```

被邀请人点击 OA 通知后，OA 后端直接调 `POST ${HOST}/auth/room/getJoinToken` 现取 10 分钟 token，再跳转 `https://<meeting-host>/?access_token=<token>`。
