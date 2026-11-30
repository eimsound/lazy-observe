# Domain Docs

How the engineering skills should consume this repo's domain documentation when exploring the codebase.

## Before exploring, read these

- **`.agents/docs/GLOSSARY.md`** (the domain glossary),
- **`.agents/docs/DECISION-PRINCIPLES.md`** (project-scoped decision heuristics), and
- **`.agents/docs/adr/`** — read ADRs that touch the area you're about to work in.

If any of these files don't exist, **proceed silently**. Don't flag their absence; don't suggest creating them upfront. The `/grill-with-docs` skill (also reached via `/improve-codebase-architecture`) creates them lazily when terms or decisions actually get resolved.

## File structure

Single-context repo (this repo):

```
/
├── .agents/docs/
│   ├── GLOSSARY.md
│   ├── DECISION-PRINCIPLES.md
│   └── adr/
│       ├── 0001-nightingale-style-alert-engine.md
│       └── ...
└── cmd/, internal/
```

## Use the glossary's vocabulary

When your output names a domain concept (in an issue title, a refactor proposal, a hypothesis, a test name), use the term as defined in `.agents/docs/GLOSSARY.md`. Don't drift to synonyms the glossary explicitly avoids.

If the concept you need isn't in the glossary yet, that's a signal: either you're inventing language the project doesn't use (reconsider) or there's a real gap (note it for `/grill-with-docs`).

## Flag ADR conflicts

If your output contradicts an existing ADR, surface it explicitly rather than silently overriding:

> _Contradicts ADR-0006 (bounded accepted asynchronous telemetry work), but worth reopening because…_
