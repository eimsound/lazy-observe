# Decision Board Schema & Authoring Guide

`scripts/board.mjs` serves `assets/decision-board.html`, which renders structured JSON screens published into `<sessionDir>/screens/<id>.json` and writes user submissions into `<sessionDir>/responses/<id>.json`.

Every screen MUST include:
- `kind`: `"round"` or `"review"`
- `id`: safe identifier matching `/^[a-zA-Z0-9_-]{1,64}$/` (e.g. `"round-1"`, `"round-2"`, `"review-1"`)
- `title`: non-empty display title

---

## 1. Screen Kind: `"round"`

Used during the grilling loop to present a frontier round of decisions (plus any Two-Way Door items automatically settled by `validated` project principles).

```json
{
  "kind": "round",
  "id": "round-1",
  "roundNumber": 1,
  "title": "Round 1 — 数据层与任务调度边界",
  "subtitle": "2 个待决问题 · 1 项已按项目原则自动收敛",
  "questions": [
    {
      "id": "Q1",
      "title": "异步任务队列的存储介质",
      "mode": "full",
      "reversibility": "one-way",
      "context": "当前系统仅部署了 Postgres，新需求需要每分钟 ~200 条可靠重试的后台任务。",
      "matchedPrinciples": [
        {
          "id": "P01",
          "status": "validated",
          "title": "优先复用现有基础设施",
          "alignment": "supports",
          "note": "Postgres 即可承接当前量级"
        }
      ],
      "principleConflict": null,
      "before": {
        "title": "当前实现 (As-Is)",
        "summary": "目前在 HTTP 请求内同步执行外部 webhook，超时直接报错返回。",
        "diagram": {
          "type": "mermaid",
          "content": "sequenceDiagram\nClient->>API: POST /order\nAPI->>Webhook: Sync HTTP call"
        },
        "code": {
          "language": "ts",
          "content": "app.post('/order', async (req, res) => {\n  await db.insert(orders).values(req.body);\n  await fetch(webhookUrl, { method: 'POST' });\n  res.status(200).json({ ok: true });\n});"
        },
        "painPoints": ["主请求被外部超时拖慢", "失败无法重试"]
      },
      "options": [
        {
          "id": "A",
          "label": "方案 A：Postgres Outbox + SKIP LOCKED",
          "recommended": true,
          "summary": "在现有 Postgres 增加 jobs 表，事务内写入，worker 轮询消费。",
          "diagram": {
            "type": "mermaid",
            "content": "sequenceDiagram\nClient->>API: POST /order\nAPI->>Postgres: Tx insert order + job\nAPI-->>Client: 202 Accepted\nWorker->>Postgres: SKIP LOCKED poll\nWorker->>Webhook: Deliver with retry"
          },
          "code": {
            "language": "diff",
            "content": "+ await tx.insert(jobs).values({ payload })\n- await fetch(webhookUrl, { method: 'POST' })\n+ res.status(202).json({ accepted: true })"
          },
          "changesFromBefore": [
            { "type": "add", "text": "新增 jobs 表与后台 worker 轮询循环" },
            { "type": "modify", "text": "POST /order 改为同事务入队并立即返回 202" },
            { "type": "remove", "text": "移除请求链路上的同步外部 HTTP 调用" }
          ],
          "pros": ["零新增运维组件", "与业务写入强事务一致"],
          "cons": ["极高吞吐下轮询延迟略高（~500ms）"],
          "tradeoff": "接受百毫秒级调度延迟，换取零额外中间件运维负担",
          "affectedAreas": ["src/db/schema.ts", "src/workers/jobs.ts"]
        },
        {
          "id": "B",
          "label": "方案 B：引入 Redis + BullMQ",
          "recommended": false,
          "summary": "新增 Redis 实例与 BullMQ 队列处理后台任务。",
          "pros": ["亚毫秒级任务派发", "内置丰富延迟/死信面板"],
          "cons": ["新增 Redis 运维与高可用成本", "存在数据库与队列双写一致性问题"],
          "tradeoff": "换取低延迟队列能力，但增加运维组件与双写复杂度",
          "affectedAreas": ["docker-compose.yml", "src/queues/webhook.ts"]
        }
      ],
      "comparisonMatrix": {
        "columns": ["维度", "当前 (As-Is)", "方案 A (Postgres)", "方案 B (Redis)"],
        "rows": [
          ["运维复杂度", "低", "低（零新组件）", "中（需部署 Redis）"],
          ["事务一致性", "无队列", "强一致（同事务）", "需额外双写保护"]
        ]
      }
    }
  ],
  "autoResolved": [
    {
      "id": "A1",
      "title": "Worker 配置文件格式",
      "decision": "继续使用现有 JSON 配置与 zod 校验，不引入 YAML 解析器",
      "principleIds": ["P01"],
      "rationale": "命中 P01（不引入额外依赖/组件），且配置解析属局部双向门决策。",
      "alternatives": ["引入 YAML", "改用环境变量平铺"]
    }
  ]
}
```

### Field Reference (`round`)

- `questions[]`:
  - `id` (required): e.g. `"Q1"`
  - `title` (required): short question headline
  - `mode`: `"full"` | `"fast-track"` | `"conflict"` (default `"full"`)
  - `reversibility`: `"one-way"` | `"two-way"` (default `"one-way"`)
  - `context`: concise factual summary (supports markdown-lite: paragraphs, `` `code` ``, `**bold**`, `- list`)
  - `matchedPrinciples[]`: `{ id, status, title, alignment ("supports" | "conflicts" | "nuanced"), note }`
  - `principleConflict`: optional string describing tension between matched principles
  - `before`: **required whenever modifying existing code/behavior**; omit or set `null` only for greenfield areas with no prior implementation. Contains `{ title, summary, diagram, code, painPoints[] }`.
  - `options[]` (required, non-empty): each has `{ id, label, recommended?, summary, diagram?, code?, changesFromBefore?, pros?, cons?, tradeoff?, affectedAreas? }`.
    - `changesFromBefore[]`: `{ type: "add" | "modify" | "remove", text }`
  - `comparisonMatrix`: optional `{ columns: string[], rows: string[][] }`
- `autoResolved[]`: optional array of `{ id, title, decision, principleIds[], rationale, alternatives[] }`

---

## 2. Screen Kind: `"review"`

> **Optional / opt-in only**: End-of-session confirmation defaults to a compact, scannable Markdown summary inline in chat (the HTML board is meant for visual Before/After comparison rounds with diagrams and diffs). Use the `"review"` screen only when the user explicitly requests browser-based form editing before disk writes.

Used at the end of a session when browser form editing is explicitly requested, so the user can review, adjust, and confirm candidate principles for `.agents/docs/DECISION-PRINCIPLES.md` and candidate ADRs for `.agents/docs/adr/`.

```json
{
  "kind": "review",
  "id": "review-1",
  "title": "会话收尾 — 确认决策逻辑与 ADR",
  "subtitle": "勾选确认后才会写入 .agents/docs/DECISION-PRINCIPLES.md 与 .agents/docs/adr/",
  "principles": [
    {
      "id": "P02",
      "action": "add",
      "defaultChecked": true,
      "suggestedStatus": "hypothesis",
      "title": "宁可显式传参，避免隐式上下文注入",
      "domain": "architecture, code-structure",
      "when": "设计跨模块依赖传递方式时",
      "rule": "通过显式函数/构造参数传递依赖，避免 AsyncLocalStorage 或全局容器魔法。",
      "tradeoff": "多写少量参数传递代码，换取调用链清晰与单测零 mock 成本。",
      "unless": "纯横切观测数据（如 traceId / logger）需穿透 >4 层调用栈。",
      "evidence": ["2026-11-30: Q2 中选择显式传入 PaymentGateway 而非全局 DI"],
      "previous": null
    }
  ],
  "adrs": [
    {
      "id": "ADR-0003",
      "filename": "0003-postgres-outbox-job-queue.md",
      "defaultChecked": true,
      "title": "Use Postgres Outbox for Background Jobs",
      "criteria": {
        "hardToReverse": "表结构与 worker 契约耦合业务事务，后续迁移需双跑",
        "surprisingWithoutContext": "团队常默认选 Redis/BullMQ，单看代码会疑惑为何用关系库做队列",
        "realTradeoff": "在低运维复杂度+事务一致 vs 毫秒级吞吐之间做了明确取舍"
      },
      "content": "# Use Postgres Outbox for Background Jobs\n\n..."
    }
  ]
}
```

### Field Reference (`review`)

- `principles[]`:
  - `id`: target principle ID (e.g. `"P02"` or existing `"P01"`)
  - `action`: `"add"` | `"promote"` | `"refine"` | `"retire"`
  - `defaultChecked`: boolean (default `true`)
  - `suggestedStatus`: `"hypothesis"` | `"validated"`
  - `title`, `domain`, `when`, `rule`, `tradeoff`, `unless`, `evidence[]`
  - `previous`: optional `{ status, title, when, rule, tradeoff, unless }` — when present on `promote` / `refine` / `retire`, the UI shows a side-by-side Before vs After comparison.
- `adrs[]`:
  - `id`, `filename`, `defaultChecked`, `title`, `criteria` (`{ hardToReverse, surprisingWithoutContext, realTradeoff }`), `content` (editable Markdown).

---

## 3. Response JSON Format (`<sessionDir>/responses/<id>.json`)

### `round` submission
```json
{
  "id": "round-1",
  "kind": "round",
  "submittedAt": "2026-11-30T10:00:00.000Z",
  "answers": [
    {
      "questionId": "Q1",
      "choiceId": "A",
      "isCustom": false,
      "customText": "",
      "note": ""
    }
  ],
  "autoResolvedOverrides": [
    {
      "id": "A1",
      "overridden": false,
      "overrideDecision": "",
      "note": ""
    }
  ],
  "generalNote": ""
}
```

### `review` submission
```json
{
  "id": "review-1",
  "kind": "review",
  "submittedAt": "2026-11-30T10:15:00.000Z",
  "principles": [
    {
      "id": "P02",
      "action": "add",
      "accepted": true,
      "status": "hypothesis",
      "title": "...",
      "domain": "...",
      "when": "...",
      "rule": "...",
      "tradeoff": "...",
      "unless": "..."
    }
  ],
  "adrs": [
    {
      "id": "ADR-0003",
      "filename": "0003-postgres-outbox-job-queue.md",
      "accepted": true,
      "content": "# Use Postgres Outbox for Background Jobs\n\n..."
    }
  ],
  "generalNote": ""
}
```

---

## 4. Diagram & Visual Authoring Guidelines

- Supported `diagram.type` values: `"mermaid"`, `"svg"`, `"code"`, `"diff"`.
- Prefer `"diff"` or `"code"` when the clearest difference is an API signature, schema table, config shape, or code skeleton.
- Prefer `"mermaid"` or inline `"svg"` when comparing component topology, request sequences, state transitions, or data flows.
- Keep Mermaid diagrams compact (**≤ 8–10 nodes**) with short labels so **改动前 (As-Is)** and **方案 (To-Be)** read cleanly side-by-side without horizontal cramming.
- Always double-check `before` against actual repository files before publishing. Never fabricate current code behavior.
