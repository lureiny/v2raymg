# CLAUDE.md — Claude 项目入口

请先阅读并遵守 `PROJECT_GUIDE.md`。该文件是 Claude 与 Codex 共享的项目事实来源；长期有效的项目背景、架构约束、构建测试入口应维护在那里,避免混合使用时两边上下文漂移。

**维护要求**: 后续凡是涉及共享项目事实、架构约束、构建/测试命令、当前工作焦点、知识库索引或长期有效约定的改动,必须更新 `PROJECT_GUIDE.md`。不要只修改 `CLAUDE.md` 或 `AGENTS.md`；这两个文件只放各自 agent 的专属入口规则。

## Claude 专属规则

- 可以继续使用 `.claude/` 配置、Claude memory、slash command 和已配置的 Claude skill。
- 如果 Claude memory 与仓库文件或当前代码冲突,以仓库文件和当前代码为准。
- 项目 wiki 操作继续按 Claude 环境中已有的 wiki 工具和 skill 执行。
- 持久项目知识更新到 `PROJECT_GUIDE.md` 或正常仓库文档,不要只写入 Claude memory。
- 处理 review findings 时,遵守 `PROJECT_GUIDE.md` 中的当前工作焦点和用户要求。
