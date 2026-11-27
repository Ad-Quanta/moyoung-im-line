# LINE Inbox 开发说明

- 源码入口是 `cmd/line-inbox`，业务运行时位于 `pkg/standalone`。
- 本地问题先验证再下结论。远端部署问题先给出核查命令，再根据用户提供的输出分析。
- 修改项目代码时用中文补充或更新对应注释。
- 禁止直接提交或推送代码。
- 执行 `go test ./...` 和 `go build ./...`。状态库测试使用 `LINE_TEST_POSTGRES_DSN` 指定的 PostgreSQL，CI 会启动测试库。
- `pkg/ltsm/wbc_generated.go` 是生成文件。执行 `go vet` 时排除 `pkg/ltsm`。
