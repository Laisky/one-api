# Hosted web search on Claude channels (Responses and Chat Completions)

OpenAI Responses requests that reach a Claude channel run through the Responses → Chat →
Claude Messages fallback. Before this change, the hosted `web_search` declaration was
admitted, priced and then silently dropped. Codex (0.166) always declares it. Now the fallback
forwards it as Claude's server-side web search tool on platforms that can run it and meter it.

Chat Completions requests get the same mapping, from `web_search_options` or from a web search
entry in `tools`. The [Chat section](#chat-completions) lists the differences; everything else on
this page holds for both formats.

## Request mapping

The first root tool whose canonical capability is `web_search` (`web_search`,
`web_search_preview`, or a dated `web_search_YYYYMMDD`) is the one mapped. Admission
priced exactly these tools.

| Responses field | Claude tool field |
| --- | --- |
| tool type | `web_search_20250305`, or the version that the caller names (see [Platforms and versions](#platforms-and-versions)); `name` is always `web_search` |
| `filters.allowed_domains` | `allowed_domains` |
| `filters.blocked_domains`, `filters.disallowed_domains` | `blocked_domains`. Setting both lists returns `400 response_fallback_not_supported` before any reservation; Claude rejects that combination. |
| `user_location` (`type: approximate`, with flattened or nested `city`/`region`/`country`/`timezone`) | `user_location` (`type: approximate`); omitted when empty |
| `search_context_size`, `search_content_types`, `indexed_web_access` | not forwarded; Claude has no equivalent |
| `external_web_access` | not forwarded; see below |
| `max_tool_calls` | `max_uses`: the caller's limit, at most 10 (`anthropic.ConvertedWebSearchMaxUses`, also the default). The reservation funds exactly these searches. With `0` no search is offered. |
| `tool_choice` | A choice of the search by its type (`{"type":"web_search"}`, `{"type":"web_search_preview"}`) becomes `{"type":"tool","name":"web_search"}`. Claude refuses to force a tool that only code may call, which is the default of `web_search_20260209` and later. When the caller names such a version and forces the search or sends `required`, the tool gets `allowed_callers: ["direct"]`, unless the caller set `allowed_callers`. The response states the `tool_choice` as the caller sent it. |

The gateway bounds its own input handling: at most 100 domains, and at most 256 bytes per
domain or location field.

### Cached mode (`external_web_access: false`)

Codex's "cached" mode still expects search results; it only asks for an indexed source rather
than live page access. Claude has no cached mode. Claude web search returns results from
Anthropic's search provider and never fetches arbitrary pages; that is `web_fetch`, which this
mapping never enables. That behavior is closer to the cached contract than dropping the tool,
so **both live and cached declarations enable Claude web search**, at the same price. Operators
who want no search on a channel can leave `web_search` out of its tooling whitelist. The request
is then rejected up front with a 400 instead of being silently degraded.

## Chat Completions

A Chat request asks for a hosted search with `web_search_options` or with a tool of type
`web_search`, `web_search_preview` or a dated version of either, in OpenAI's or Claude's spelling:

```json
{
  "model": "claude-opus-5-5",
  "messages": [{ "role": "user", "content": "What changed in Go this week?" }],
  "web_search_options": {
    "user_location": { "type": "approximate", "approximate": { "country": "US" } }
  }
}
```

| Chat field | Claude tool field |
| --- | --- |
| `user_location` in the options or the tool, flat or nested in `approximate` | `user_location` |
| `filters` in the options or the tool; `allowed_domains`, `blocked_domains` in the tool | `allowed_domains`, `blocked_domains` |
| `max_uses` in the tool, `max_tool_calls` of the request | `max_uses`: the lower one, at most 10 |
| `cache_control` in the tool | `cache_control` |
| `allowed_callers`, `response_inclusion` in the tool | the same field |
| `search_context_size` | not forwarded; Claude has no equivalent |
| `tool_choice` that names the search by type or by name | `{"type":"tool","name":"web_search"}` |

The options fill in a tool that has no location, domains or context size of its own.

Codex declares the search on every Responses request, but a Chat caller asks for it explicitly.
Chat therefore never drops a search silently. The request fails with a `400` that names the tool,
before any reservation, when:

- the platform runs no search that can be metered (`AwsClaude`, `ClaudeCompatible`);
- a function of the request already has the name `web_search`;
- `max_uses` or `max_tool_calls` allows no call;
- both an allowed and a blocked domain list are set, or a setting cannot be read;
- the channel's tooling does not allow or price `web_search`.

When a gateway MCP server provides `web_search`, that server runs the search and Claude gets no
second one. Beside other gateway tools, Claude may search in each round of the tool loop. The
allowance is reserved once for the request, and every search of every round is charged.

The answer is an ordinary Chat message, or its stream. The searches are listed in the gateway
extension `web_search_calls` of the message or the delta:

```json
"web_search_calls": [{ "id": "srvtoolu_01...", "query": "go release", "status": "completed" }]
```

Reservation, settlement and logging are those of [Billing](#billing).

## Platforms and versions

| Channel | Mapping | Reason |
| --- | --- | --- |
| `Anthropic` (first-party) | `web_search_20250305` | See below. |
| `Azure` (Claude on Microsoft Foundry) | `web_search_20250305` | Azure tool admission requires an explicit channel price. Deployments hosted on Azure support no other version. |
| `VertextAI` (Claude model) | `web_search_20250305` | Google-managed Claude offers no other version. |
| `AwsClaude` (Bedrock) | dropped; `400` on Chat or when `tool_choice` forces the search | Bedrock offers no Claude web search, and its receipt parser has no `server_tool_use` counters, so a search could not be metered. |
| `ClaudeCompatible` | dropped; `400` on Chat or when `tool_choice` forces the search | Third-party Claude-compatible hosts have no documented server-tool contract. |
| Chat-only upstreams | dropped | Unchanged. No Chat adaptor maps hosted web search, and no tool billing is invented for them. |
| MCP-orchestrated Responses fallback | dropped | MCP rounds keep their existing tool handling. Chat forwards the search. |

A converted search is always the basic version, because OpenAI's formats promise `url_citation`
annotations. Claude cites a search only when it reads the results itself. From `web_search_20260209`
on, a program that Claude writes reads and filters them (dynamic filtering). In live tests on
2026-12-22 (Claude Haiku 5.5, Chat, Responses and `/v1/messages`) its answers had no citation at all,
and the input was not smaller; the basic version returned citations every time.

A caller that names a version of Claude's tool (`web_search_20260209` in `tools`, in Chat or
Responses) gets that version on every platform that runs a search, with the settings it states in
Claude's own words, such as `max_uses` and `allowed_domains`. The provider refuses a version that it
does not have. `/v1/messages` always forwards the caller's version.

The doc source for versions and platforms is
<https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-search-tool> (verified 2026-12-22).
With dynamic filtering, Claude runs provider-provisioned code execution. Its blocks are never
exposed as caller tool calls. Anthropic does not charge for that code execution, and the default
Anthropic tooling policy leaves `code_execution` unpriced.

## Response rendering

- Each Claude `server_tool_use` block named `web_search` becomes a Responses
  `web_search_call` item with ID `ws_<suffix>`, where the suffix is the Claude
  `srvtoolu_` ID with the prefix removed. The item carries
  `action: {"type":"search","query":...}` and a status:
  - `completed` when a result list arrives.
  - `failed` when the result is an error object, or when no result arrives before the
    message ends.
- **JSON:** the output is ordered message, reasoning, `web_search_call` items, then caller tool calls.
- **SSE:** each search emits `response.output_item.added` (`in_progress`),
  `response.web_search_call.in_progress`, `response.web_search_call.searching`,
  `response.web_search_call.completed` (successful searches only), and `response.output_item.done`.
  All of these events share one `output_index`. The message keeps index 0, as before. Indexes are
  allocated in arrival order, and `response.completed.output` is sorted by index.
- No server-side block (`server_tool_use`, `mcp_tool_use`, `*_tool_result`) ever leaks as a
  caller `function_call`.
- Text written before a search round and text written after it is joined with a blank line.
- `pause_turn` is not resumed automatically. It surfaces as a completed response.

## Citations

Anthropic requires that the sources of a web search are shown to the end user. Each
`web_search_result_location` citation of a Claude text block, or of its `citations_delta` events,
becomes an OpenAI annotation:

| Format | Buffered | Streamed |
| --- | --- | --- |
| Chat | `message.annotations[]`: `{"type":"url_citation","url_citation":{"url","title","start_index","end_index"}}` | `delta.annotations[]`, in one chunk after the text they cover |
| Responses | `output_text.annotations[]`: `{"type":"url_citation","url","title","start_index","end_index"}` | `response.output_text.annotation.added`, and again in the finished part |

- `start_index` and `end_index` delimit the cited text block in the finished message, which joins all
  text blocks. They count Unicode code points from 0, and the end is exclusive, as in OpenAI's own
  answers. They are neither bytes nor UTF-16 units.
- A block that cites several passages of one page lists the page once.
- Citations of documents (`char_location`, `page_location`, `content_block_location`) and of
  `search_result` blocks have no URL of the web and no OpenAI annotation. They are left out; the text stays.
- `cited_text` and `encrypted_index` have no OpenAI field and are left out.
- Annotations of earlier answers that a client replays are not sent to a converted upstream request.
- The other way round, `url_citation` annotations of an OpenAI Responses upstream reach Chat clients:
  buffered in the message, streamed once with the last chunk. Offsets count the joined text.
- A `/v1/messages` caller of a non-Claude upstream gets no citations. Claude's
  `web_search_result_location` needs an `encrypted_index` that only Claude can issue, and Claude
  would refuse a made-up one when the client replays the answer. The text stays unchanged.
- The answer of a gateway tool loop is its last round, with the annotations of that round. Its
  `usage` is the sum of all rounds.

## Other Claude tools

A Chat or Responses request may declare the tools that Anthropic defines in Claude's own form, beside
ordinary functions. The declaration reaches Claude unchanged:

```json
"tools": [
  { "type": "bash_20250124", "name": "bash" },
  { "type": "web_fetch_20250910", "name": "web_fetch", "max_uses": 3 }
]
```

| Tools | Who runs them | Rule |
| --- | --- | --- |
| `bash_*`, `text_editor_*`, `computer_*`, `memory_*`, `wait_*` and the toolsets | the caller | A call is an ordinary `tool_calls` entry (Chat) or `function_call` item (Responses) named after the tool; its `role: "tool"` or `function_call_output` answer goes back as `tool_result`. No charge besides tokens. |
| `web_fetch_*`, `code_execution_*`, other server tools | Claude | Allowed and priced by the channel's tooling as on `/v1/messages`. Up to `max_uses` (10 without one) paid uses are reserved, and the reported uses are charged. |
| `tool_search_tool_*` | Claude | Free. `defer_loading: true` of a function is forwarded only beside a tool search. |
| `advisor_*` | Claude | Only on `Anthropic` channels whose tool whitelist does not exclude it, and not beside gateway tools. The advisor model is reserved and charged at its own prices. |

A `400` names the tool when Claude cannot run it on the platform or the gateway cannot meter it:
server tools without a price, every server tool except tool search on Bedrock, and `mcp_toolset`,
because Chat and Responses have no `mcp_servers`. Other upstreams that have no such tool get the same
`400`. Beta tools need the caller's `anthropic-beta` header, as on `/v1/messages`.

**Toolsets.** Two toolsets can have a member of the same name. A call of a member therefore states its
toolset: `toolset_name` beside `function` in Chat, `namespace` in Responses. Send it back with the
history. With one toolset the gateway adds a missing name; with several it answers `400`.

**`tool_choice`** may name a declared tool by its type, as in `{"type":"bash_20250124"}`. The same
works for tools of gateway MCP servers (`{"type":"kb.lookup"}`). `allowed_tools` covers all of them and
the web search. Claude does not know this choice, so it gets only the allowed tools, with the mode as
its `tool_choice`.

**`parallel_tool_calls: false`** becomes `disable_parallel_tool_use: true` in Claude's `tool_choice`,
also when the request has no `tool_choice`. `none` has no such setting.

**Limits.** Claude applies `max_uses` to a whole turn. In a gateway tool loop its own tool blocks go
back to it unchanged, so it counts the uses of earlier rounds and still sees their results. Claude has
no limit for all tools together, so `max_tool_calls` is divided between the web search, the other tools
that Claude runs and the gateway's tools; their sum never exceeds it, and the reservation covers the same
number. A tool whose own `max_uses` is lower passes the rest on. The request fails with a `400` when a
tool would get no call, or when a tool cannot be limited (`code_execution_*`).

### Beta names on Vertex AI

Vertex AI channels forward the caller's `anthropic-beta` names in one header. These rules differ from
the Claude API:

- A beta that Vertex AI does not offer, such as `web-fetch-*`, `code-execution-*`, `files-api-*`,
  `fast-mode-*` or `mcp-client-*`, gets a `400` that names it.
- `context-1m-*` gets a `400` for Claude Sonnet 4, because Google publishes no price for its prompts over
  200,000 tokens. Claude Sonnet 4.5 has one (see `docs/manuals/billing.md`), so the name is forwarded.
- Names without effect there (`oauth-*`, `prompt-caching-*`, `extended-cache-ttl-*`, `redact-thinking-*`,
  `advanced-tool-use-*`) are left out, because coding clients send them with every request.
- Unknown names are forwarded. Vertex AI refuses the ones it does not know, free of charge.

Bedrock channels send the names of the header and of the body's `anthropic_beta` together. They answer
`context-1m-*` for Claude Sonnet 4 and 4.5 with the same `400`, and Bedrock judges every other name.

### Tools defined in the conversation

A `/v1/messages` request can define a tool in `messages`, with a `tool_addition` block that carries the
whole definition. Such a tool needs the same whitelist entry and price as one in `tools`, is reserved
with it and is charged in the same way. A channel that converts Messages requests answers `400`; declare
the tool in `tools` there.

## History replay

Codex replays `web_search_call` items verbatim. On fallback they are accepted and lowered:

- fidelity admission accepts them, and `state.FallbackLowering` carries them through hydrated
  chains so the converter sees them;
- the converter removes the item without splitting the surrounding assistant turn and prefixes that
  model response's answer with a deterministic `[Web search: ...]` note, so the model still knows
  the answer came from a search;
- the reasoning of that same model response is omitted: Claude's `server_tool_use` /
  `web_search_tool_result` blocks cannot be reconstructed from Responses items (Codex keeps only
  the typed action), and Claude rejects replayed thinking whose assistant message changed
  (`thinking ... blocks in the latest assistant message cannot be modified`).

The searches' findings already live in the assistant text that follows. Native Responses passthrough is unchanged,
and other hosted items (`code_interpreter_call`, `file_search_call`, `mcp_call`, …) still fail
closed with `state_not_portable`.

## Billing

The fallback uses the same server-tool billing path as native Claude Messages:

1. Admission is unchanged: `tooling.ValidateResponseBuiltinToolsWithExclusions` requires a
   whitelisted, priced `web_search`. The Anthropic default is 10 USD per 1,000 searches, which is
   5,000 quota per search; channel tooling pricing overrides it.
2. **Reservation:** when the search is forwarded, the Chat reservation adds 10 searches at the
   admitted per-call price (`anthropic.ConvertedWebSearchMaxUses`, which is also the converted
   tool's `max_uses`, so the hold bounds the searches). A complete receipt refunds the unused part. A missing
   or incomplete receipt keeps the funded estimate.
3. **Settlement:** the Claude response handlers merge `usage.server_tool_use.web_search_requests`
   by maximum, so cumulative and duplicate stream receipts never add up. When no receipt counter is
   present, they fall back to the observed search blocks. `tooling.ApplyBuiltinToolCharges` then
   charges `count × price` once.

When the gateway runs tools for the request, the `usage` of the answer is the sum of all provider
rounds, which is what the request is charged for. This holds in all three formats. For a round whose
provider reports no usage it states an estimate, as the consume log does: the counted prompt and answer,
or the reserved tokens when nothing can be counted. The charge is then at least that estimate, because
a missing receipt can keep the whole reservation.

**Example:** a request whose upstream reports `web_search_requests: 2` at 17 quota per search,
with 11 input and 7 output tokens at ratio 1, settles at **18 + 2 × 17 = 52 quota**.

Tests:

- `relay/controller/response_fallback_claude_websearch_test.go` covers JSON, SSE, replay, the
  unsupported-platform and reservation-delta cases, and filter rejection.
- `relay/controller/chat_claude_web_search_test.go` covers Chat: every way to ask for the search on
  every platform, JSON and SSE, refusals, forced choices, prices, retries and gateway tools.
- `relay/controller/claude_citations_test.go` covers citations in both formats, JSON and SSE, several
  text blocks, non-ASCII text, gateway tools and replay.
- `relay/controller/chat_claude_tools_test.go`, `claude_toolset_test.go`, `claude_tool_choice_test.go`,
  `claude_tool_limits_test.go` and `claude_vertex_betas_test.go` cover the other Claude tools in Chat and
  Responses.
- `relay/adaptor/openai/responseapi_annotation_test.go` covers annotations of Responses upstreams.
- `relay/adaptor/anthropic/converted_web_search_test.go` and `web_search_render_test.go` cover
  the conversion and rendering.
- `relay/adaptor/openai/responseapi_web_search_history_test.go` covers history lowering.
- `relay/state/fallback_lowering_test.go` covers the state lowering table.

Removing or doubling the fallback `ApplyBuiltinToolCharges` call makes the JSON and SSE ledger
assertions fail: they settle at 18 and 86 instead of 52.
