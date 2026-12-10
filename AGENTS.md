# AGENTS.md — Codex 项目入口

请先阅读并遵守 `PROJECT_GUIDE.md`。该文件是 Claude 与 Codex 共享的项目事实来源；长期有效的项目背景、架构约束、构建测试入口应维护在那里,避免混合使用时两边上下文漂移。

**维护要求**: 后续凡是涉及共享项目事实、架构约束、构建/测试命令、当前工作焦点、知识库索引或长期有效约定的改动,必须更新 `PROJECT_GUIDE.md`。不要只修改 `CLAUDE.md` 或 `AGENTS.md`；这两个文件只放各自 agent 的专属入口规则。

## Codex 专属规则

- 以 `PROJECT_GUIDE.md` 获取共享项目背景,但修改前仍需核对当前代码和相关测试。
- 不依赖 Claude memory、Claude slash command 或 Claude-only skill；共享文件里提到 memory 状态时,只当历史线索,必须用仓库文件和当前代码确认。
- 对“是什么 / 怎么工作 / 为什么”类问题,相关时先查看 `wiki/knowledge/`,再读实现。
- 修改代码前先阅读受影响实现、调用方和附近测试。
- Go 代码修改后运行 `gofmt`。
- 可行时运行聚焦测试；涉及共享行为或跨包契约时再扩大到 `go test ./...`。
- 不要继续在 `PROJECT.md` / `STATUS.md` / `TASKS.md` / `DECISIONS.md` 这些历史重构文档上累加新状态,除非任务明确要求清理历史文档。

## 常用命令

```bash
make build
make build-full
make proto
go test ./... -race -count=1
go test ./pkg/proxy/systemtest -run TestDegradedLocalSocks5ProxyChain -v
XRAY_BIN=/path/to/xray go test ./pkg/proxy/systemtest -tags=integration -v
```
