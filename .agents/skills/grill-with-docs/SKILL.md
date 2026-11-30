---
name: grill-with-docs
description: A relentless interview to sharpen a plan or design with a live visual Before/After comparison board, while distilling project-scoped decision principles (so fewer questions are needed over time) alongside a domain glossary and ADRs.
---

# Grill with Docs

Interview the user relentlessly until you reach a shared understanding, while sharpening the project's domain model, presenting visual before-vs-after option comparisons on a local web board, and distilling reusable project decision logic so future rounds require progressively fewer questions.

## Before starting

1. Silently check if `.agents/docs/GLOSSARY.md`, `.agents/docs/DECISION-PRINCIPLES.md`, or `.agents/docs/adr/` already exist in the project root, and read them if present.
2. Create files **lazily**: never create `.agents/docs/GLOSSARY.md`, `.agents/docs/DECISION-PRINCIPLES.md`, or `.agents/docs/adr/` until something belongs in them (and never write `.agents/docs/DECISION-PRINCIPLES.md` without end-of-session user confirmation).
3. Finding _facts_ is your job, never the user's. When a frontier question needs a fact from the environment (filesystem, code paths, schemas, tools), dispatch a sub-agent with a fresh context window to find it so every `before` (As-Is) view reflects repository truth. Don't block on unrelated exploration: ask the settled parts of the frontier now while downstream questions wait.

## Grilling & Progressive Autonomy

Map the plan as a **design tree**: every decision branches into the decisions that hang off it. Work the tree in **rounds**. The **frontier** is every decision whose prerequisites are already settled.

### 1. Route each frontier node by Reversibility × Principle Match

Match each frontier question against `.agents/docs/DECISION-PRINCIPLES.md` using the 3-tier protocol in [PRINCIPLES-FORMAT.md](./PRINCIPLES-FORMAT.md):

1. **Auto-Resolve (`autoResolved[]`)**: **Two-Way Door** (local, cheap to reverse) + matches `validated` principle(s) with **no conflict** → resolve automatically, omit from main questions, and disclose transparently in the board's Auto-Resolved section with 1-click override.
2. **Fast-Track Confirm (`mode: "fast-track"`)**: **One-Way Door** (irreversible: schema, public contract, architecture boundary, high lock-in) + matches `validated` principle(s) with **no conflict** → keep in frontier with the aligned recommendation pre-selected and tagged `[Pxx]`.
3. **Full Visual Comparison (`mode: "full"` | `"conflict"`)**: New area, only `hypothesis` match, or **conflicting principles** → show the full Before/After & multi-option visual comparison (highlighting conflicts explicitly when `mode: "conflict"`).

> Never treat a `hypothesis` principle as permission to auto-resolve. Only `validated` principles can converge Two-Way Door items.

### 2. Choose Browser Board vs. Inline Chat

Use the directory containing this `SKILL.md` as `<skill-dir>`.

- **Default to the Visual Decision Board** (`<skill-dir>/scripts/board.mjs` + [BOARD-SCHEMA.md](./BOARD-SCHEMA.md)) for **grilling rounds** involving structural/architectural changes, Before-vs-After code/flow diffs, multi-option trade-offs, or ≥ 2 frontier questions. Reserve HTML screens for visual comparisons — do **not** render giant multi-form HTML pages for the end-of-session review unless explicitly asked.
- **Use concise inline chat** when a round is a single trivial wording/scope clarification, if Node / a browser is unavailable, and **by default for the end-of-session confirmation gate**.

### 3. Visual Comparison Standards

- Whenever modifying existing code or behavior, **ALWAYS** populate `before` (As-Is) grounded in actual codebase inspection, and list concrete `changesFromBefore` (`add` / `modify` / `remove`) on every option.
- For greenfield features with no prior implementation, omit `before` and compare candidate options side-by-side.
- Prefer `"diff"` / `"code"` visuals for concrete API/schema/skeleton deltas and compact `"mermaid"` / `"svg"` diagrams (≤ 8–10 nodes) for flows, topologies, and state transitions.

### 4. Board Lifecycle Commands

Keep all temporary board state in the OS temp directory — **never** inside the project repository.

1. Initialize once per session:
   ```bash
   node <skill-dir>/scripts/board.mjs init --project <repo-slug>
   ```
2. Write the round JSON matching [BOARD-SCHEMA.md](./BOARD-SCHEMA.md) to `<sessionDir>/round-N.json` (or pipe via stdin `--file -`) and publish:
   ```bash
   node <skill-dir>/scripts/board.mjs publish --session <sessionDir> --file <sessionDir>/round-1.json --auto-start --open
   ```
3. Reply to the user with the board URL and a compact 2–4 line summary (frontier question count, auto-resolved count, and any principle conflicts), then wait for their turn.
4. When the user responds (after submitting on the board or replying in chat), read their board submission:
   ```bash
   node <skill-dir>/scripts/board.mjs read --session <sessionDir> --id <round-id>
   ```
   Merge the structured board response with any follow-up notes in chat (**chat corrections take precedence**).

Each round the user answers reshapes the tree: settled decisions push the frontier outward and unblock downstream questions. Recompute the frontier and publish the next round.

## During the session

### Challenge against the glossary

When the user uses a term that conflicts with the existing language in `.agents/docs/GLOSSARY.md`, call it out immediately. "Your glossary defines 'cancellation' as X, but you seem to mean Y. Which is it?"

### Sharpen fuzzy language

When the user uses vague or overloaded terms, propose a precise canonical term. "You're saying 'account': do you mean the Customer or the User? Those are different things."

### Discuss concrete scenarios

When domain relationships are being discussed, stress-test them with specific scenarios. Invent scenarios that probe edge cases and force the user to be precise about the boundaries between concepts.

### Cross-reference with code

When the user states how something works, check whether the code agrees. If you find a contradiction, surface it: "Your code cancels entire Orders, but you just said partial cancellation is possible. Which is right?"

### Update GLOSSARY.md inline

When a term is resolved, update `.agents/docs/GLOSSARY.md` right there. Don't batch these up: capture them as they happen. Use the format in [GLOSSARY-FORMAT.md](./GLOSSARY-FORMAT.md).

`GLOSSARY.md` should be totally devoid of implementation details. Do not treat it as a spec, a scratch pad, or a repository for implementation decisions. It is a glossary and nothing else.

### Distill Decision Logic (In-Memory Scratchpad)

After reading each round's choices, custom mixes, `autoResolved` overrides, and rationale notes, analyze **why** the user chose as they did and queue candidate principle updates in memory:

- **New recurring judgment** (passes the Abstraction Test in [PRINCIPLES-FORMAT.md](./PRINCIPLES-FORMAT.md)) → draft as **`add`** (`hypothesis`, evidence: 1).
- **Consistent alignment** with an existing `hypothesis` principle → draft as **`promote`** to `validated` (evidence +1).
- **Override of a recommendation or `autoResolved` item** → highest-value signal; extract the exception boundary and draft as **`refine`** (`When` / `Unless` update) or **`retire`**.

**CRITICAL**: Do **NOT** write to `.agents/docs/DECISION-PRINCIPLES.md` mid-session. Keep candidate principle changes in your scratchpad until the user confirms them at the end of the session.

## End of session: Consolidate, Confirm, Persist, Cleanup

The grilling interview is done when the frontier is empty and nothing is left silently assumed. Before acting on the design:

1. **Consolidate principles**: Deduplicate candidate principles against existing `.agents/docs/DECISION-PRINCIPLES.md`, resolve contradictions, keep within the lean cap in [PRINCIPLES-FORMAT.md](./PRINCIPLES-FORMAT.md).
2. **Filter ADRs sparingly**: Only propose an ADR when all three are true (see [ADR-FORMAT.md](./ADR-FORMAT.md)):
   1. **Hard to reverse**: the cost of changing your mind later is meaningful
   2. **Surprising without context**: a future reader will wonder "why did they do it this way?"
   3. **The result of a real trade-off**: there were genuine alternatives and you picked one for specific reasons
3. **User confirmation gate**: If any principle updates or ADRs are proposed, present a **compact, scannable Markdown summary inline in chat by default** (a 1-line-per-principle summary table + concise bullet list of created/merged/updated ADRs and delivery plan) so the user can approve, toggle `hypothesis`/`validated`, or drop items in one glance before disk writes. Only publish a `kind: "review"` browser screen (`board.mjs publish ...`) if the user explicitly asks to edit every field in a browser form.
4. **Persist confirmed artifacts**: Write **only** user-confirmed entries (from their chat reply, or from `board.mjs read ...` if a `review` screen was requested) to `.agents/docs/DECISION-PRINCIPLES.md` and `.agents/docs/adr/`.
5. **Cleanup**: If a local board server was started during earlier rounds, stop it once the session is confirmed:
   ```bash
   node <skill-dir>/scripts/board.mjs stop --session <sessionDir>
   ```
6. Do not start implementing code until the user confirms you have reached a shared understanding.

## File structure

```
/
├── .agents/
│   └── docs/
│       ├── GLOSSARY.md
│       ├── DECISION-PRINCIPLES.md
│       └── adr/
│           ├── 0001-event-sourced-orders.md
│           └── 0002-postgres-for-write-model.md
└── cmd/, internal/
```
