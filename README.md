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
DB_DSN="postgres://.../im" LINE_RUNTIME_SCHEMA="line_runtime" ./line-inbox
```

服务从 `DB_DSN` 和 `LINE_RUNTIME_SCHEMA` 读取数据库配置，启动时创建该 schema，并按 `pkg/standalone/migrations` 执行 migration。监听地址、扫码登录和 Router 收件箱地址使用代码默认值。

服务提供健康检查和 router 兼容的 provision API。`LINE_RUNTIME_SCHEMA` 指定的 schema 保存 LINE 登录、实时操作游标、E2EE 密钥恢复材料和独立发送记录。

## Docker

不再需要复制或挂载 YAML 配置文件。Compose 复用 Router 所在的 `im-net`，服务地址是 `http://line-inbox:29320`。使用主仓部署时，由主仓 Compose 管理容器。

```bash
docker compose up --build -d
curl -fsS http://127.0.0.1:29320/health
```

启动前在环境中设置 `DB_DSN` 和 `LINE_RUNTIME_SCHEMA`，通过主仓部署时使用主仓根目录 `.env` 的同一配置。

## 当前功能

- LINE 邮箱登录、二维码登录和远端注销
- 仅接收绑定后的实时新消息
- 文本、图片和音频发送
- LINE E2EE 文本和媒体
- 独立业务状态表
- 明文媒体的消息发送与 OBS 上传状态记录
