# Fork inventory

This fork (`patched`) carries features on top of upstream `main`. A daily sync merges upstream into `patched`. This page lists each feature, the fork-owned files that hold it, the hook points it keeps in upstream files, and the doc that states its invariants. Use it to review a sync merge: a conflict or an upstream change near a hook point names the feature at risk.

Two rules keep the merge cheap:

- A feature lives in fork-owned files (most end in `_fork.go` or have a feature name upstream does not use). An upstream file keeps only a short call into them, away from the ends of lists where upstream appends and at least one line away from a line that upstream edits often: git reports a conflict when both sides change adjacent lines.
- `scripts/fork-footprint` counts the fork's lines in each upstream file and function and fails when a count rises above `docs/fork-footprint.tsv`. It also fails when an upstream file with fork lines has no row in a table on this page, or when a function with fork lines is not named in its file's rows. A table row may have outer pipes or not. The first cell of a row holds the file paths, and the other cells name the functions, as `Func` or `Recv.Func`, in a list that ends in a colon: `Func`: or `A`, `B` and `C`:, with or without a space before the colon. Join the list with commas, "and" or both: other text between two names ends the list, so `` `A` or `B`: `` and `` `A`/`B`: `` name only B, and `` `A` (`f.go`): `` and `` **`A`**: `` name nothing. A code span after a colon, up to the next period, or in other prose is not a name, so `` `A`: `B` and `C`: `` names only A; name the function that holds the fork lines, not the code it calls, and end its sentence before the next list. The check does not prove that the holder calls what follows its colon. A backslash-escaped backtick is text. A path named only in prose, in a "Fork files" list or in a fenced code block does not count; a fence line may have any indent, so a fence in a nested list item counts as one. As on GitHub, a fence belongs to the list item that holds its opening line, or to the top level: a line indented less than that item's content ends the item and the fence, and a fence line at most three spaces deeper than the content closes it. An opening fence line four or more spaces deeper than that content, the top level included, opens no fence on GitHub: for example, it is indented code, paragraph text when a paragraph line comes directly before it, or raw HTML in an HTML block. The check reads it as a fence that the first non-blank line indented less than it ends. The check starts a list item at every list marker that is not a thematic break and does not follow every CommonMark block start, so it differs from GitHub in more forms than these known ones: a line that continues a list item's paragraph without its indent ends the item; a lone marker before a blank line starts an empty item that GitHub ends at the blank line and the check keeps open; and the check starts an item where GitHub starts none, at a `-` that underlines a heading, at a number other than 1 that would start a new list directly after paragraph text, at an empty marker directly after paragraph text and at a marker inside an HTML block. In each of these forms a table that GitHub shows fenced after such an item can count as hook rows; do not write the inventory in these forms. The check also reads a table inside an HTML block, such as rows between `<div>` and `</div>` with no blank line, as hook rows, while GitHub shows that block as raw HTML and no table; do not put the inventory table in an HTML block. Closing them needs a CommonMark block parser, not one more rule per block start. A rise needs a decision in a pull request: lower the count elsewhere, or raise the budget with `go run ./scripts/fork-footprint -write` and say why.

## Reserve gate

Keeps the last part of the Claude Max logins' weekly quota for exempt callers. It includes the manual and automatic hold, the hold book and its state file, and the wind-down note.

- Invariants: `docs/reserve-gate.md`. Proof on every pick path: `sdk/cliproxy/auth/reserve_gate_matrix_test.go`. Smoke run: `scripts/reserve-gate-smoke/`.
- Fork files: `internal/config/reserve_gate.go`, `sdk/cliproxy/auth/reserve_gate.go`, `sdk/cliproxy/auth/reserve_gate_state.go`, `sdk/cliproxy/auth/reserve_winddown.go`, `sdk/cliproxy/auth/conductor_selection_fork.go`, `sdk/cliproxy/auth/conductor_cooldown_fork.go`, `internal/runtime/executor/helps/claude_reserve_winddown.go`.

| Upstream file | Hook |
|---|---|
| `sdk/cliproxy/auth/conductor_selection.go` | `pickNextLegacy`, `pickNextMixedLegacy`: `reservePickLocked` directly after the candidate loop, not beside `canInspectUnavailableAffinity`, a line upstream edits often; in the session-restore refresh, `filterLocked` before upstream's empty-pool branch and its refusal (`if errFilter != nil`) inside that branch, which already unlocks, looks up the transient logins and returns. `pickNext`, `pickNextMixedOnce`: `reserveCheckFor`; the scheduler fast path does not know the gate, so `reserve.blocks` sends a gated request to the legacy path (`pickNextLegacy`, `pickNextMixedLegacy`), which filters it with `reservePickLocked`. `pickNextMixed`: upstream's `pickNextMixed` is renamed `pickNextMixedOnce`, and the fork's `pickNextMixed` wraps it. |
| `sdk/cliproxy/auth/conductor_cooldown.go` | `markResult`: `recordQuotaResultLocked`, which also cools a Codex login whose main window is full (`quota_codex_full.go`). `setConfigSnapshotLocked`: `applyReserveGateConfig` before `runtimeConfig` is stored, not after it, where upstream edits the refresh condition. `ResetQuota`, `resetQuotaIf`: upstream's `ResetQuota` body is `resetQuotaIf`, which adds the `due` check, `clearReserveObservationsLocked` (directly after `sort.Strings(models)`: it must run before `persistLockedWithAdoption`, which saves the credential with `m.mu` released, and not beside that call, where it conflicted on 2026-12-28) and the deferred `dropReserveReading`; the fork's `ResetQuota` (`conductor_cooldown_fork.go`) calls it. |
| `sdk/cliproxy/auth/conductor_home.go` | `pickHomeDispatchSelection`, `dispatchHomeSelection`: upstream's `pickHomeDispatchSelection` is renamed `dispatchHomeSelection`; the fork's `pickHomeDispatchSelection` gates Home dispatch and calls it. |
| `sdk/cliproxy/auth/conductor.go` | `Manager` embeds `managerQuota`. |
| `sdk/cliproxy/auth/home_concurrency.go` | `SafeResponseHeaders`: a hold refusal's headers. |
| `internal/runtime/executor/claude_executor_execute.go`, `internal/runtime/executor/claude_executor_stream.go` | `Execute`, `ExecuteStream`: `ApplyClaudeReserveWindDownNoteDoc` below the "User rules" comment. |
| `internal/config/parse.go` | `validateStartupConfig`: `validateReserveGateYAML` before decoding, `validateForkConfig` after it. |

New upstream code that builds a candidate pool (a loop over `m.auths`) is not gated until it calls the gate. The matrix test fails for the paths it knows; read each new pool builder in a sync merge.

## Conditional fallback credentials (`fallback-when`)

A Claude API key (credit key) serves a model only while every higher-priority credential is blocked by a model limit (`model-limit`) or any limit (`limit`). Credit keys never serve non-exempt callers while the reserve gate withholds credit.

- Invariants: `docs/reserve-gate.md` (credit keys).
- Fork files: `internal/config/claude_fallback_when.go`, `sdk/cliproxy/auth/fallback_when.go`, `internal/watcher/synthesizer/config_fork.go`.

| Upstream file | Hook |
|---|---|
| `sdk/cliproxy/auth/conductor_selection.go` | `availableAuthsForRouteModelForRequest`, `transientlyUnavailableSessionAffinityAuthIDs`: `filterConditionalFallbacks`. `routeAwareSelectionRequired`: `authFallbackWhenModelLimit`. `selectorContextForAvailableAuths`: `usesPrevalidatedCandidates` replaces `isBuiltInSelector`. |
| `internal/watcher/synthesizer/config.go` | `synthesizeClaudeKeys`: `applyClaudeKeyForkAttributes`, after the header attributes. |

## Weekly selectors (`earliest-reset`, `pace`)

Two `routing.strategy` values: spend the credential whose weekly window resets first, or spread each credential's weekly quota over the time left.

- Fork files: `internal/config/pace.go`, `sdk/cliproxy/auth/selector_earliest_reset.go`, `sdk/cliproxy/auth/selector_pace.go`.

| Upstream file | Hook |
|---|---|
| `sdk/cliproxy/service_config.go` | `routingRuntimeState` pace fields. `sameSelectorConfigExceptRebindOnModels`: their comparison. `normalizedRoutingRuntimeState`: the pace settings. `newRoutingSelectorWithExisting`: the two strategies. |
| `internal/config/config_types.go` | `NormalizeRoutingStrategy`: `normalizeForkRoutingStrategy` as its default case, so the runtime and `-check-config` accept the two strategies. |

## Quota reads, quota state and limit refusals

On-demand usage reads of the Max and Codex logins, the quota state file, and the refusal that names the limit and its reset.

- Invariants: `docs/reserve-gate.md` (usage reads, their 3-second timeout).
- Fork files: `sdk/cliproxy/auth/quota_usage.go`, `sdk/cliproxy/auth/quota_usage_codex.go`, `sdk/cliproxy/auth/quota_codex_full.go`, `sdk/cliproxy/auth/quota_state.go`, `sdk/cliproxy/auth/quota_refusal.go`, `sdk/cliproxy/auth/selector_quota_limit.go`, `internal/runtime/executor/codex_usage_identity_fork.go`.

| Upstream file | Hook |
|---|---|
| `sdk/cliproxy/auth/conductor_selection.go` | `ReconcilePoolCooldownTerminalError`: `keepForkRefusal` (`quota_refusal.go`) around upstream's result, so a named limit and a reserve hold survive it. |
| `sdk/cliproxy/auth/selector.go` | `modelCooldownError` embeds `namedQuotaLimit`. `Error`, `Headers` and `SafeResponseHeaders`: they use it. `Error`: `resetTimeSuffix` ends the message, after upstream's last-error text. |
| `sdk/cliproxy/auth/conductor_refresh.go` | `StartAutoRefresh`: `runQuotaStateTicker`. |

## Max pool headers on credit keys

A credit key's response carries the Max logins' rate-limit headers, so a client that meters by them sees the pool.

- Fork file: `sdk/cliproxy/auth/quota_pool_headers.go`.

| Upstream file | Hook |
|---|---|
| `sdk/cliproxy/auth/conductor_execution.go` | `executeMixedOnce`: `withMaxPoolHeaders`. |
| `sdk/cliproxy/auth/conductor_stream.go` | `executeStreamWithModelPoolAndAttemptHook`: `withMaxPoolHeaders`, after `syncActiveAuth`, which can replace the attempt's auth. No function outside this file has both the attempt's auth and the stream headers. |

## Rate-limit headers and the client Retry-After cap

Upstream 429 rate-limit headers reach the client; `max-client-retry-after-seconds` caps Retry-After on OpenAI-compatible routes.

- Invariants: `docs/client-retry-after-cap.md`.
- Fork files: `sdk/api/handlers/retry_after_cap.go`, `sdk/api/handlers/rate_limit_headers.go`, `internal/api/server_routes_retry_after.go`, `sdk/api/handlers/openai/openai_responses_websocket_retry_after_cap.go`, `sdk/api/handlers/claude/code_handlers_ratelimit.go`, `sdk/cliproxy/auth/home_concurrency_ratelimit.go`, `internal/runtime/executor/openai_compat_executor_ratelimit.go`.

| Upstream file | Hook |
|---|---|
| `internal/api/server.go` | `NewServer`: `SetClientRetryAfterCapSeconds`. |
| `internal/api/server_reload.go` | `UpdateClientsContext`: `SetClientRetryAfterCapSeconds` on a change. |
| `internal/api/server_routes.go` | `setupRoutes`: `clientRetryAfterCapMiddleware`. |
| `sdk/api/handlers/handlers_errors.go` | `WriteErrorResponse`: `EchoRateLimitHeaders`. |
| `sdk/api/handlers/claude/code_handlers.go` | `WriteErrorResponse`: `EchoRateLimitHeaders`. `claudeErrorDetail`: the error body's `reset_time` and `reset_seconds` fields. `toClaudeErrorWithResolvedStatus`: fills them with `claudeErrorResetFromText`, and puts the retry hint before the reset time with `InsertBeforeResetTime`. |
| `sdk/api/handlers/openai/openai_responses_websocket_forward.go` | `buildResponsesWebsocketErrorPayload`: `capWebsocketRetryAfter`, on the finished headers object, not inside upstream's header loop. `normalizeResponsesWebsocketTerminalErrorPayloadWithSeqShift`: `capTrustedRetryAfter`, on the headers upstream writes into a passed-on error frame. |
| `sdk/cliproxy/auth/home_concurrency.go` | `SafeResponseHeaders`: upstream rate-limit headers. |
| `internal/runtime/executor/openai_compat_executor.go` | `statusErr` embeds `statusErrRateLimit`. |
| `internal/runtime/executor/claude_executor_request.go` | `classifyClaudeUpstreamErrorWithCooling`: `FilterUpstreamRateLimitHeaders`. |

## Credit balance refusal and API credits

Anthropic's "credit balance is too low" 400 and its "reached your specified [workspace] API usage limits" 400 (a Console spend limit) become a credential-wide 402, so the key cools down and the request rotates. The management API shows a Max login's Console API credit grant.

- Invariants: `docs/api-credits.md`.
- Fork files: `internal/runtime/executor/claude_executor_credit_balance.go`, `internal/api/handlers/management/api_credits_fork.go`.

| Upstream file | Hook |
|---|---|
| `internal/runtime/executor/claude_executor_request.go` | `classifyClaudeUpstreamErrorWithCooling`: `claudeCreditBalanceRefusal`. |
| `internal/api/handlers/management/api_tools.go` | `APICall`: `withAPICredits`. |

## Configuration

The fork's settings live in fork structs that upstream's types embed inline, so their YAML and JSON keys are unchanged.

- Example keys: `config.fork.example.yaml` (upstream's `config.example.yaml` carries none). `internal/config/config_fork_example_test.go` loads it.
- Fork files: `internal/config/config_fork.go` (`ForkConfig`, `ForkRoutingConfig`, `ForkClaudeKey`, `normalizeForkRoutingStrategy`, `validateForkConfig`), `internal/config/config_v8_fork.go` (v8 paths, `fallback-when` group checks), `internal/watcher/diff/config_diff_fork.go` (change lines).

| Upstream file | Hook |
|---|---|
| `internal/config/config.go` | `Config` embeds `ForkConfig`, after `SDKConfig`. |
| `internal/config/config_types.go` | `RoutingConfig` embeds `ForkRoutingConfig` after `Strategy`; `ClaudeKey` embeds `ForkClaudeKey` before `BaseURL`. |
| `internal/config/config_v8.go` | `buildV8Paths`: `forkV8Prefixes`, before `walk` is declared. `ExpandV8Groups`: `validateForkV8Groups` after the list check. |
| `internal/config/parse.go` | See the reserve gate. |
| `internal/watcher/diff/config_diff.go` | `BuildConfigChangeDetails`: `appendForkConfigChanges` after its nil check. |

## Other upstream files

| Upstream file | Fork change |
|---|---|
| `.gitignore` | Python caches of the smoke scripts. |
| `sdk/cliproxy/service_auth_sync_test.go` | `TestHandleAuthUpdates_SameRevisionWaitDoesNotWaitForOtherAuthInBatch`: accepts either registration order, because upstream's workers start the two registrations in either order. |
| `internal/registry/models/models.json` | The four `user-agent` overrides say Codex 0.180.0, as the constant and the tests do. Upstream c56f8f375 left them at 0.154.0. Take upstream's lines once it moves them. |

## Hooks that can conflict again

Replayed over the 16 upstream merges from 2026-12-05 to 2026-12-26, the hooks as they stand conflict in 2 merges. These stay where they are, because no line near them was stable when upstream changed the code around them:

- `reservePickLocked` in `conductor_selection.go`: it must run after the candidate loop and before the empty-pool check, and upstream once added a line there (`isAntigravityKeepalive`).
- `recordQuotaResultLocked` in `markResult`: upstream moved the whole block above it into `applyCredentialResult`.
- The `statusErrRateLimit` embed and the pace fields of `routingRuntimeState`: a longer field name makes `gofmt` realign every line of the struct.
