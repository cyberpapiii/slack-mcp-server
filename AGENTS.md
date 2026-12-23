# Agent guide: local slack-mcp-server fork

A **local fork** of [korotovsky/slack-mcp-server](https://github.com/korotovsky/slack-mcp-server) with agent-oriented changes on top of upstream v1.3.0. It is not the npm release path and does not use Slack's official MCP. On this machine it runs through **Plug**, from `bin/slack-mcp-server`.

## Commands

```bash
go test ./pkg/handler   # inner loop: the package you are changing
make check              # the whole gate, the same target CI runs (about 10s warm): lint + test + test-protocol
make prepare            # go mod tidy + go fmt; no other target rewrites tracked files
make deploy-local       # sign, install into bin/, restart Plug's server (Slack tools drop for a few seconds, up to a minute)
make rollback-local     # swap back the binaries the last deploy replaced, and restart
```

`make help` lists the rest. No setup is needed beyond Go: tests use an in-process fake Slack and need no credentials. `scripts/perf.sh [since] [until]` reads Plug's daily logs and prints latency, cold starts and failed calls per tool; pass a deploy date to compare before and after.

## Finishing a change

1. `make check` passes.
2. Commit to `master`. Merge finished branches locally and delete them. `origin` is upstream and is fetch-only; Rob's fork is `personal`, and it is public. Push only when asked.
3. If Go code changed, run `make deploy-local` from the main checkout (a worktree is refused).
4. Check the change through Plug's Slack tools, not only in tests. A client keeps the tool list it started with, so new tools and descriptions need a new session.

Source, `bin/` and the running process can drift apart. `make deploy-local` checks the new PID; `go version -m bin/slack-mcp-server | grep vcs` shows which commit was built.

**Signing and Keychain.** Both binaries are signed with the Developer ID certificate for team `HJF7LN64XX`, identifier `com.robdezendorf.slack-mcp.oauth`. The Makefile pins it by fingerprint because two identities share its name; keep the team and identifier on renewal (August 2031). The target proves the staged server can read the Keychain with prompts disabled before it touches `bin/`, so a failed check leaves Plug running. For a new Keychain grant, run `make deploy-local KEYCHAIN_INTERACTIVE=1` at the Mac and choose **Always Allow**. Never widen the item ACL or use an unsigned binary to get past the check.

## Where things live

| What | Where |
|------|-------|
| Plug's config for this server | `~/Library/Application Support/plug/config.toml`, `[servers.slack]` |
| Client entry | `~/.cursor/mcp.json` → `plug connect` |
| Server log (Plug drops stderr) | `~/Library/Logs/slack-mcp-server/server.log` |
| How each area works, and why | `docs/architecture.md`: read the section for the area you are changing |
| Presets and output format | `docs/agent-presets.md`; environment variables are in the README |
| Vocabulary | `CONCEPTS.md` |
| Solved problems | `docs/solutions/` (frontmatter: `module`, `tags`, `problem_type`) |
| Old plans and decision logs | `docs/plans/`, `.audit/`: history, not current behavior; `.ignore` hides them from ripgrep (`rg --no-ignore` searches them) |

## Code map

```
cmd/slack-mcp-server/main.go   → flags, cache warmup goroutine, transport
cmd/slack-mcp-auth/            → OAuth login helper; writes the rotating credential to macOS Keychain
pkg/capability/              → catalog.go owns tool metadata and scopes, select.go owns presets and CLI/env selection
pkg/server/                  → registration (server.go), handler wiring (handlers.go), browser gate, middleware; server/auth: API-key auth for sse/http
pkg/handler/                 → one handler per tool family, in its own file with its Slack interface and tool specs; messages.go is the one message pipeline, csv_result.go the CSV contract, errors.go the one error mapping (TypeError), settings.go startup config, approval.go the prepare/execute gate
pkg/provider/                → credential mode, Slack clients (WebClient, edge), SWR cache + lifecycle, lookup API (lookup.go), browser session
pkg/slackcreds/              → the credential type (token + session cookies)
pkg/oauthcred/               → rotating user OAuth credential: record, Keychain store, refresh lock, refresher, PKCE login, identity check
pkg/keychain/                → macOS Keychain access (cgo) and the slow-prompt warning; shared by the OAuth and browser stores
pkg/cachedir/                → per-user cache directory shared by the caches and the OAuth lock
pkg/slackhttp/               → the one hand-built Slack POST: 429/status/body cap/ok:false decode
pkg/approval/                → prepare/execute token store
pkg/limiter/                 → the per-method pacing table (each row holds its rate and burst) and the one retry loop
pkg/text/                    → message/block-kit formatting
pkg/transport/               → the outgoing HTTP client: proxy, TLS, user agent
pkg/telemetry/               → per-request attempt, retry and wait counts
pkg/envutil/                 → truthy/falsy environment values
pkg/version/                 → build version
pkg/test/util/               → live integration-test harness
```

## Adding or changing a tool

1. Add its row to `pkg/capability/catalog.go`: title, hints, presets, `Requires`, `CacheReady`, `ChannelAllowlist`, `Approval`, scopes.
2. Declare its schema and handler in the family's `Tools()` in `pkg/handler`.
3. Update the README tables. Tests check them against the catalog, and `TOOL_COUNTS` and the size budgets in `scripts/protocol-check.py` against the served list.
4. A new Slack read needs a method on `WebClient`, a row in `reads` (`pkg/limiter/pacing.go`) and a call in `TestUnitEveryReadHasAPacingRow`.
5. Plug serves only what `SLACK_MCP_ENABLED_TOOLS` names in its config. A new tool stays hidden until it is added there and the server restarts.

## Rules that are easy to break

- **Never call `saved.markCompleted` without arguments.** It completes every open to-do.
- **Do not remove `SLACK_MCP_OAUTH_KEYCHAIN_ACCOUNT` to get the server back up.** It hides 9 tools and reports nothing wrong. Log in again: `slack-mcp-auth login --client-id <id> --team <T> --user <U> --replace --preset legacy-full`, then restart.
- Never hand out or store the raw `*slack.Client`. OAuth rotation replaces it, so a stored one ends in `token_expired`. Use `WebAPI()`.
- Do not bring back `github.com/rusq/slackdump/v3/auth`; it links a headless browser. Use `pkg/slackcreds`.
- Handlers return `(nil, err)`. `handler.TypeError` maps errors once, and the middleware logs each call once. A write that reads Slack first marks that read's failure (`readError`, `provider.ErrNothingWritten`) so it stays retryable.
- Never log message text, search queries or `request.Params`, at any level.
- Avoid `logger.Fatal` on background cache paths.
- Never commit tokens, cache JSON files or `.env`. Tokens live in the environment Plug resolves and in the Keychain.
- Startup does not wait for the cache, and a bad browser session degrades instead of exiting. Upstream does neither; keep ours.

## Tests

- Anything that waits (retries, pacing, timers) runs inside `testing/synctest`, where waits take no real time. One test on the real clock was once 24 of the suite's 27 seconds.
- Build test clients with a nil `limiter.Pacing`, which paces nothing.
- `make test` prints package names only; a failing package prints its full output.
- Live Slack tests carry the `integration` build tag and need secrets (`make test-integration`). `make lint` vets them.
- `pkg/text/blocks_test.go` pins the rich-text quote and preformatted output that every message tool returns, because slack-go has changed those types before.

## Merging upstream

1. `git fetch origin && git rev-list --left-right --count HEAD...origin/master` (429 ahead, 0 behind on 2026-12-23).
2. Merge on a backup branch first (`codex/pre-upstream-update-YYYYMMDD`), and only when asked.
3. Prefer upstream for shared infrastructure and keep local tool and handler behavior. Map upstream's `auth.Provider`, `auth.ValueAuth` and `auth.NewValueAuth` to `pkg/slackcreds`.
4. `make check`, deploy, then try one read tool and one local-only tool.

## Rob's preferences

- No upstream PRs or contributions. This is a personal fork.
- Summarize updates in plain, simple English, release-notes style.
- Say so before changing what a tool returns or accepts.
