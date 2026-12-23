## 内网多人协同自检与云效 MR 闭环（MeshBot MCP）

当在已接入 `MeshBot` 的内网/云效代码仓库（如众流 `codeup.aliyun.com/63043643cb9d006848793bd7/...` 或已加入 `~/.mesh-bot/config.json` 监听列表的本地仓库）进行需求开发、Bug 修复或提交代码时（不用于 KoKLam GitHub PR，GitHub PR 仍走 `koklam-pr-bot`）：

1. **暂不自动建单**：默认**不要自动调用 `mesh_create_issue` 创建新工单**（仅当用户明确要求建单时再建）；若当前仓库已绑定云效工单，直接复用即可。
2. **提交 commit / WIP 后触发审查并评论**：开发完成提交改动（或 WIP）后，调用 `mesh_review_local(repo_path="<本地仓库绝对路径>", agent_session="<agent>:<session_id>", wait=true)` 触发审查并等待精简结构化结论（MeshBot 会自动把审查评论写入已关联的云效工单）。
3. **返回修复项由用户交给开发 Agent 修复**：若返回 `CHANGES_REQUESTED`（或 `NEEDS_DECISION` / 跨人冲突），不要私自开启后台自动改代码，直接把 `findings` 与 `fix_prompt` 清晰整理返回给用户（由用户交给对应开发 Agent 修复）；修复提交后继续走第 2 步复审。
4. **通过后向开发分支提 MR（PR）即暂停**：若返回 `PASS` 且无跨人冲突，调用 `mesh_create_mr(repo_path="<本地仓库绝对路径>")` 向开发分支创建云效合并请求（自动关联工单），**到此暂停并汇报 MR 链接，严禁自动合并**。
