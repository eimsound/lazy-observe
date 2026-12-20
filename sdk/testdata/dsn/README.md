# Shared DSN Conformance Corpus

`cases.json` is the single source of truth for the shared lazy-observe DSN grammar:

```text
http(s)://<host>[:<port>]/p/<project-slug>@<token>[/]
```

All six DSN parsers consume `cases.json` in their unit tests:

- Go SDK (`sdk/go/dsn.go`)
- Node SDK (`sdk/node/packages/node/src/dsn.ts`)
- Browser SDK (`sdk/browser/packages/browser/src/dsn.ts`)
- Bundler plugin (`sdk/browser/packages/bundler-plugin/src/upload.ts`)
- Python SDK (`sdk/python/lazy_observe/dsn.py`)
- MCP client (`internal/mcp/client.go`)

## What belongs here

- `valid`: DSNs that every parser must accept, including the optional single trailing `/` (which must produce the exact same `endpoint`/`origin`, `project`, and `token` as the form without a trailing `/`). Valid entries use `lo_...` tokens so ingest SDKs and `internal/mcp.ParseDSN` can consume them verbatim; the bundler plugin test substitutes `lo_` → `los_` to test its upload-token surface against the exact same URL/path grammar.
- `invalid`: DSNs that every parser must reject (multiple trailing slashes, extra path segments, missing/wrong prefix, empty slug/token, userinfo, query string, fragment, extra `@`, unsupported scheme, unclosed IPv6 host, invalid port). Whenever an invalid entry carries a token, `secret` names the substring that must never appear in any parser error message or cause.

## Repository layout note

`cases.json` intentionally lives outside any published SDK package so it is not shipped in release artifacts. For the nested Go module (`sdk/go`), `sdk/go/dsn_test.go` loads `../testdata/dsn/cases.json` relative to the source file and fails hard if the file is missing. That keeps missing-corpus errors loud inside this repository, with the consequence that running `go test` on `github.com/eimsound/lazy-observe/sdk/go` from a standalone Go module cache (outside this repository checkout) will fail on the missing file.

## Parser-specific rules kept in each parser's own tests

Some parsers enforce stricter rules or inherit URL-library behaviors beyond the shared grammar; those remain tested locally next to each parser rather than bending this shared corpus:

- **Token prefix contracts**: Node and Browser SDKs reject `los_`/`lou_` by default and support `requiredTokenPrefix`; the bundler plugin requires `los_`; `cmd/lazy-observe mcp` enforces `lou_` after `internal/mcp.ParseDSN`.
- **Character & percent-decoding strictness**:
  - `internal/mcp.ParseDSN` rejects decoded ASCII spaces (`<= 0x20`), control characters (`<= 0x20` or `0x7f`), and `/` in both slug and token, and additionally rejects decoded `@` in the token (while accepting decoded `@` in the slug: `/p/app%40x@tok/` yields project `app@x`).
  - Node, Browser, and the bundler plugin reject whitespace-only slugs (e.g. `/p/%20@tok`), reject control/whitespace characters in tokens, and reject invalid `%XX` escapes (`decodeURIComponent`). `internal/mcp.ParseDSN` also rejects `/p/%20@tok` via its ASCII space/control check.
  - Go (`sdk/go/dsn.go`) and Python (`sdk/python/lazy_observe/dsn.py`) accept a whitespace-only slug such as `/p/%20@tok` (checking decoded slug emptiness without trimming, while still rejecting whitespace-only tokens). Python's `urllib.parse.unquote` also passes invalid `%XX` sequences through unchanged, whereas Go's `net/url.PathUnescape` rejects them.
- **Default-port serialization, outer whitespace, and URL normalization**:
  - WHATWG `URL`-based parsers (Node, Browser, bundler plugin) strip default ports (`:80`/`:443`) via `URL.origin`, trim leading and trailing ASCII C0 controls and spaces, and normalize dot segments and backslashes in paths (for example, `/p/app@tok/x/..` normalizes to `/p/app@tok/` and is accepted by the three JS parsers, whereas Go, Python, and MCP reject it).
  - `internal/mcp.ParseDSN` trims outer whitespace with `strings.TrimSpace`, whereas the Go SDK (`sdk/go/dsn.go`) does not trim outer whitespace, and Python's `urllib.parse.urlsplit` strips only leading ASCII C0 controls and spaces (leaving trailing spaces intact).
  - Go `net/url` and Python `urllib.parse` preserve explicit default ports (`:80`/`:443`) in the parsed endpoint.
