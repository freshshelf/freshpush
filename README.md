# Fresh Push · 新鲜记统一推送

Fresh Push 接收家庭 NAS 的到期数量摘要，通过华为 Push Kit 向已验证的鸿蒙设备发送通知。库存、照片、账号和提醒时间留在各自的 NAS。服务停机期间，家庭仍可使用清单和独立的微信推送。

[阿里云安装、验收和回退手册](docs/aliyun-deploy.md) 可直接交给服务器运维人员或部署助手。云端上线后，旧的 NAS 会继续按原配置工作。先验证试点手机，再由家庭管理员单独切换。

## 组成

- 单实例 Go 服务使用 SQLite 保存家庭、设备、去重记录和逐台投递结果。数据库与加密密钥需分别备份。
- Compose 将公共 API 和维护后台分别映射到宿主机回环地址的 8092 和 8093。仅通过 HTTPS 代理公开 `/api/v1/`，后台经 SSH 隧道访问。不要将程序裸跑在公网主机上。
- 默认 `FRESH_APPROVED=false`。开放邀请前核对隐私说明和两类推送权益。应用私钥、管理口令和加密密钥均从挂载文件读取。

## 运行测试

使用 Go 1.25 或满足 go.mod 要求的更高版本。测试在本地生成临时密钥并模拟华为响应，无需网络发送权限或生产凭证。

```sh
go mod verify
go test -race ./...
go vet ./...
CGO_ENABLED=0 go build -trimpath -o freshpush .
```

## 服务约定

所有业务请求使用 JSON。注册后用 `Authorization: Bearer <家庭凭证>` 认证。每次写入（注册除外）还需携带唯一的 `Idempotency-Key`，为 8 到 96 个字母、数字、下划线或连字符。网络异常重试需沿用同一键和原始请求体。设备引用为每次授权独立生成的 32 位小写十六进制字符串。

| 操作 | 路径（相对 /api/v1） | 约束 |
|---|---|---|
| 激活 | POST /register | 一次性 inviteCode 和 protocolVersion=1，返回 familyId、credential |
| 申请验证 | POST /devices/bind | id、token、consentVersion=1。返回 verificationId、expiresAt、version。确认码仅发到手机 |
| 验证 | POST /devices/verify | verificationId、六位字符串 code、confirmTransfer=true。成功后撤销该令牌的旧归属 |
| 核对令牌 | POST /devices/refresh | id、version、token。变更时撤销旧版本并返回 409，重新验证 |
| 撤销 | DELETE /devices/{id} | JSON 请求体带 version。重复撤销不会影响新版本 |
| 发送 | POST /push | requestId 与幂等键相同，按上海业务日校验。仅接受数量摘要和固定测试文案 |
| 查询 | GET /status | 返回本家庭和已验证设备的 id、version。加 requestId 参数则查询指定投递 |

每日汇总示例，日期和设备版本请使用实际值。

```json
{
  "requestId": "20261216-daily-001",
  "businessDate": "2026-12-16",
  "template": "expiry_reminder",
  "devices": [{"id": "f70cf169cfa640cb964ad7d133762e8c", "version": 1234}],
  "data": {"days": 7, "expiringCount": 3, "includeOverdue": true, "expiredCount": 1}
}
```

单机测试使用 `test_notification` 和空对象 `data`。HTTP 202 表示仍在处理。提交响应丢失时先查状态，只有 404 才可重试原请求。华为受理不代表手机已收到。服务在投递途中重启，会把已进入发送阶段的目标标为结果未知，未开始的目标标为中断，两者均不自动重发。去重及排障记录保留 30 天。
