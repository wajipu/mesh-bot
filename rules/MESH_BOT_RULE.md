## 内网多人协同自检与云效 MR 闭环（MeshBot MCP）

当在已接入 `MeshBot` 的内网/云效代码仓库（如 `codeup.aliyun.com/<org-id>/...` 或已加入 `~/.mesh-bot/config.json` 监听列表的本地仓库）进行需求开发、Bug 修复或提交代码时：

1. **暂不自动建单**：默认**不要自动调用 `mesh_create_issue` 创建新工单**（仅当用户明确要求建单时再建）；若当前仓库已绑定云效工单，直接复用即可。
2. **遇到跨人依赖阻塞或需团队确认暂停时，必须同步飞书群（单一身份、单一话题）**：开发中若因前置分支未合流、跨模块接口未对齐、或需要队友/团队拍板而暂停，**不要只在终端静默暂停**，也**不要再另外调 `lark-cli --as user` 用个人账号重复发主群**；统一调用 `mesh_update_issue_stage(workitem_id="<工单号如UVUN-1901>", stage="已阻塞", summary="<阻塞原因与需要团队确认的问题>", sync_feishu=true)`，由 MeshBot 自动复用同一个任务话题同步。
3. **读取飞书群协作回复与 @我/@露娜 上下文**：当用户要求查看同事刚在飞书群里反馈的问题、拍板口径或恢复阻塞任务时，直接调用 `mesh_thread_context(issue_key="<工单号如UVUN-1901>")` 或 `mesh_thread_context(mention_only=true)` 获取完整的飞书话题上下文（原消息 + 全部回复 + 发信人 + @提及），再据此继续修改代码。
4. **提交 commit / WIP 后触发审查并评论**：开发完成提交改动（或 WIP）后，调用 `mesh_review_local(repo_path="<本地仓库绝对路径>", agent_session="<agent>:<session_id>", wait=true)` 触发审查并等待精简结构化结论（MeshBot 会自动把审查评论写入已关联的云效工单）。
5. **返回修复项由用户交给开发 Agent 修复**：若返回 `CHANGES_REQUESTED`（或 `NEEDS_DECISION` / 跨人冲突），不要私自开启后台自动改代码，直接把 `findings` 与 `fix_prompt` 清晰整理返回给用户（由用户交给对应开发 Agent 修复）；修复提交后继续走第 4 步复审。
6. **通过后向开发分支提 MR（PR）即暂停**：若返回 `PASS` 且无跨人冲突，调用 `mesh_create_mr(repo_path="<本地仓库绝对路径>")` 向开发分支创建云效合并请求（自动关联工单），**到此暂停并汇报 MR 链接，严禁自动合并**。
