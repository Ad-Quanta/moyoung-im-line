# LINE Inbox 独立服务

本仓库只保留 LINE Inbox 运行链路，不再依赖 Matrix、Dendrite、mautrix 或 bridgev2。

## 本地构建

需要 Go 1.26 或更高版本。语音转码需要 FFmpeg。数据库集成测试使用 `LINE_TEST_POSTGRES_DSN` 指定的测试库，测试角色需要创建临时 schema 的权限。

```bash
go test ./...
./build.sh
```

## 启动

```bash
./line-inbox -config line-inbox.yaml
```

在 `line-inbox.yaml` 填写 `database_schema`。服务使用 `DB_DSN` 连接，启动时创建该 schema，并按 `pkg/standalone/migrations` 执行 migration。

服务提供健康检查和 router 兼容的 provision API。配置的 `database_schema` 保存 LINE 登录、实时操作游标、E2EE 密钥恢复材料和独立发送记录。

## Docker

复制 `line-inbox.yaml.example` 为 `line-inbox.yaml`，将两处密钥设为 im-router 实际使用的 `bridges.provision_secret`。Compose 复用 router 所在的 `im-net`，服务地址是 `http://line-inbox:29320`。使用主仓部署时，由主仓 Compose 管理容器。

```bash
docker compose up --build -d
curl -fsS http://127.0.0.1:29320/health
```

启动前在环境中设置 `DB_DSN`，通过主仓部署时使用主仓根目录 `.env` 的同一连接串。按运行环境填写 `inbox.push_url`。

## 当前功能

- LINE 邮箱登录、二维码登录和远端注销
- 仅接收绑定后的实时新消息
- 文本、图片和音频发送
- LINE E2EE 文本和媒体
- 独立业务状态表
- 明文媒体的消息发送与 OBS 上传状态记录
