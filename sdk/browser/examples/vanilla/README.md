# Vanilla example

Build the `sdk/browser` workspace first (see [sdk/browser/README.md](../../README.md) or run `mise run sdk-browser` from the repository root), then run `mise exec -- pnpm dev` in this directory and open the printed URL with `?dsn=http://127.0.0.1:3100/p/default@YOUR_TOKEN`.

The buttons create a real SDK error and a same-origin traced `fetch("/")` request, reporting both to the local gateway configured in `dsn`.
