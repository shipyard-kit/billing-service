# docs/tasks — 任务归档(项目记忆)

每次任务对话结束后,在此按**任务**建一个 Markdown 文件:目标、结论、关联 PR(带 ID + 状态)、决策、遗留待办。作为跨会话的全局项目记忆。

## 约定

- 文件名:`YYYY-MM-DD-<kebab-任务名>.md`
- 顶部状态块(Status / Date / Related PRs);PR 用完整链接标 [MERGED]/[OPEN]/[CLOSED]
- 规划类任务无 PR 时,关联对应设计文档

## 索引

| 日期 | 任务 | 状态 | 关联 |
|---|---|---|---|
| 2026-08-02 | [Vector fan-out billing ingestion](2026-08-02-vector-billing-ingest.md) | ✅ 当前默认推送模式契约 | `README.md` |
| 2026-07-11 | [**Stripe 订阅/账单/计费打通 —— 项目任务与交接文档**](2026-07-11-stripe-billing-plan.md) | 🟢 P0/P1/P1.5/F0 已上线;P2/P3/F1 未开工(**交接入口,状态以此为准**) | [stripe-billing-integration-plan.md](../stripe-billing-integration-plan.md) · accounts #18-#22 #30 · 本仓 #6 #8 #11 |
