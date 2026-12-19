# Slack MCP modernization and isolated protocol rehearsal

Local fork based on 8a39ef1. Keep the existing binary, Plug configuration,
signing setup and running agents untouched. All verification here uses
fixtures, empty demo homes, private temporary directories or loopback.

## Changes and checks

1. Compare against a binary built from 8a39ef1 in a temporary directory.
   Run `make lint && make test && make test-protocol BASELINE=/absolute/path/to/baseline`.
   The baseline is optional for subsequent protocol checks. The harness compares
   both original presets, names, required inputs, prior property constraints
   and annotations. Descriptions and optional additions can change. Always
   use a trusted locally built demo binary.
2. MCP Go 1.10.0 and Slack Go 0.36.0 were checked in separate passes.
   Keyword search uses search.messages. Compare the keyword and semantic
   paths using TestKeywordAndSemanticMessageIdentity. Ranking, entitlements
   and private Slack endpoints require separate field validation.
3. Method lanes share cooldown after 429s. Only known reads on the paced
   path can retry. Four matching read families share overlapping calls
   within a client generation. Results are copied on contention. There is
   no persistent Slack message cache. Check TestReadOverlap and
   BenchmarkSharedReadClone. First use of the new hashed workspace, user
   and credential-mode directory cache performs a cold refresh. Explicit
   file overrides must be isolated by their owner.
4. Request logs count paced attempts, joined reads, retries, aggregate queue
   wait and text/image content bytes. These exclude direct unpaced requests,
   JSON envelopes and structured copies. A shared call charges its initiating
   request. The optional entry log contains only an argument count. The field
   harness reports p99 and failure counts without dumping failure bodies.
5. See [focused profiles and limits](../agent-presets.md#focused-profiles).
   New optional inputs and a download output schema enlarge the full catalog.
   Existing approval tokens are single-use and process-local for five minutes.
   Full stores reject new prepares at 4096 unexpired records per store.
6. The wire harness checks three initialized stdio revisions and 2026-07-28
   per-request discovery, lists, private revalidation hints, resources and
   local status. HTTP checks include authentication, invalid origins and
   mismatched headers. Streamable HTTP now requires auth before discovery,
   and rejects browser Origin headers. This is a native-agent endpoint.
   Plug protocol gates remain unchanged. The SDK can serve modern requests
   when explicitly addressed. No production modern negotiation was exercised.
   Run the SDK checks separately with
   `go test -mod=readonly -race github.com/mark3labs/mcp-go/server -run 'Test(MCPServer_SendProgressNotificationToClient|DuplicateRequestIDKeepsOriginalCancellable|Pagination|ToolPages|StdioServerListenRejectsCanceledContext|TaskAugmentedToolCall_TasksCancelStopsHandler)'`.
   Those are SDK tests. Slack does not advertise new task, skill or multi-round tools.

## Promotion boundary

The isolated Plug branch `codex/isolated-slack-promotion` is a library rehearsal
against mock stdio. Run `cargo test --offline -p plug-core --lib modern`
for the gateway protocol matrix. Candidate checks require equal catalog,
health, identity, protocol and current generation. Reject during outstanding
work, pending approval windows or unresolved outcomes. Rejection before
publication preserves the old route. Never replay uncertain mutations.

Do not run deploy-local for a seamless migration. It stops the upstream.
The installed daemon has no new promotion entry point. The changed catalog
will fail the strict comparison. Before any live migration, introduce a
reviewed compatibility policy for these specific schema changes, guarantee
one OAuth and cache writer across generations, exercise a reverse handoff
with new and existing clients, and verify approval and event delivery across
the switch. Keep the incumbent if any prerequisite fails. Normal rollback
before activation requires no service action.

## December 19 follow-up

The signed server and helper from ad6c391 were installed. The Slack upstream
subsequently negotiated 2026-07-28 under Plug's auto policy. The earlier
promotion boundary describes the original rehearsal. It does not establish
the version selected by a later runtime. Verify it with `plug servers`.

`make check-upgrades` builds a baseline from committed HEAD, checks stable
direct module patch releases in a temporary copy, verifies modules, runs lint
and race tests, then compares the candidate's tool contracts against that
baseline. Pseudo-versions, replacements and prereleases are excluded. Review
the printed diff before applying it. No installation or credentials are
required. The protocol check also enforces catalog byte budgets per profile.
