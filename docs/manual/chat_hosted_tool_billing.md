# Provider-hosted tools on Chat upstreams: prices, estimates and limits

This page covers tools that the provider runs itself (web search, code execution, …) when the
channel's upstream speaks Chat Completions, for callers of all three API formats. OpenAI, Azure and
other Responses upstreams, native Claude channels, and DeepSeek's own Search/Fetch
([separate page](deepseek_tool_billing_compatibility.md)) have their own rules. Gemini models on
Gemini and Vertex AI channels are described [at the end](#googles-tools-on-gemini-and-vertex-ai).

## Admission

| Provider behind the channel | Tool | Result |
| --- | --- | --- |
| known | has a price in the provider's defaults or in the channel's tooling | forwarded and charged |
| known | no known price | `400` naming the tool, before anything is sent |
| unknown (`OpenAI Compatible`, `Custom`, `Proxy`, `Ollama`, resellers) | no price in the channel's tooling | forwarded without a charge; one WARN for each request |
| unknown | has a price in the channel's tooling | forwarded and charged |

A price in the channel's tooling always replaces the provider's. A channel whitelist applies to the
tool names of the table below. Up to ten uses of each priced tool are reserved before the request is
sent; the unused part is refunded at settlement.

## Prices and counters

| Provider | Tool or switch | Price | How uses are counted |
| --- | --- | --- | --- |
| Groq | `browser_search` | USD 0.005 per search, 0.001 per opened page | `executed_tools` of the message |
| Groq | `code_interpreter` | USD 0.18 per hour | not reported: the whole request time, if code ran |
| OpenRouter | `openrouter:*` server tools, `web` plugin, `:online` | in `usage.cost` | `usage.cost`, else `server_tool_use_details`, else the request's limit |
| Zhipu | `web_search` with `enable` or `search_query` | CNY 0.01–0.05 by engine | not reported: ten uses |
| Z.ai | `web_search` with `enable` or `search_query` | USD 0.01 | not reported: ten uses |
| Alibaba | `enable_search`, `-internet` models, on Bailian also `web_search_options` | CNY 0.003 (turbo), 0.004 (others) | `x_tools.search.count` with `include_tool_usage: true`; else one use, or ten for the agent strategies |
| Volcengine Ark | `web_search_options` | CNY 0.02 | `usage.tool_usage.web_search` |
| Baidu Qianfan | `web_search_options`, `web_search.enable` | CNY 0.005 | `usage.prompt_tokens_details.web_search` |
| Baichuan | the medical search of Baichuan-M2-Plus and M3-Plus, `web_search` tool with `enable` | CNY 0.03 | `usage.search_count` |
| Moonshot | `builtin_function` `$web_search` | none: Moonshot ended it on Chat Completions | refused without an operator price |
| DeepSeek | `deepseek_web_search`, `deepseek_read_url` | free | — |
| Mistral | connectors on Chat | not published for Chat | refused without an operator price |
| iFlytek Spark V2 | `web_search` tool, `web_search_options` | not published | refused without an operator price |
| xAI | `web_search`, `web_search_options`, `code_interpreter` | USD 0.005 per call | `usage.server_side_tool_usage_details` |
| xAI | `x_search` | USD 0.005 per returned post, 0.01 per profile | the same; without it ten posts for each call |
| xAI | `file_search`, a search in an attached file | USD 0.0025, 0.005 per call | the same |

Some providers do not read `web_search_options` as OpenAI does:

- Alibaba Bailian has `enable_search` instead, so the gateway sends that and charges its price.
- iFlytek Spark Pro, Max and 4.0 Ultra search on every request unless told not to. The gateway switches
  that search off for a caller who did not ask for one.
- Baichuan-M2-Plus and Baichuan-M3-Plus search medical sources on their own and have no switch to
  turn that off. Ten searches are reserved for each request, the reported ones are charged under the
  tool name `web_search`, and a channel whitelist without that name does not refuse these models.
- SiliconFlow and StepFun ignore the field, so the request is refused with `400`.

An answer that breaks off before it could report the uses is charged for the most uses the request
allows. Ten uses is a commercial estimate: none of these providers documents a maximum. Set a price
in the channel's tooling to correct an estimate that is too high for your traffic.

Every charge that is not proven by the answer is labelled in the consume log: `estimated_charge` is
`true` and `billing_estimated_tools` lists the tools with the reason
(`tool_uses_not_reported`, `tool_run_time_not_reported`, `tool_kind_unknown`).

## xAI: Chat and Messages requests with its tools use the Responses API

xAI runs its tools only on `/v1/responses` and refuses them on `/v1/chat/completions`. A Chat or
Messages request that declares one of the tools above is therefore converted to the Responses API and
its answer back; every other request still uses Chat Completions. What differs from a plain request:

- The calls that xAI runs itself are not part of the answer, so a client never tries to answer them.
- `search_context_size` and `metadata` are not sent, because xAI refuses them. `blocked_domains` of a
  search becomes `excluded_domains`.
- A search that `tool_choice` demands is forced only if it is the only tool. Otherwise the model
  decides, because xAI accepts no choice of one of its own tools.
- xAI's settings, such as `allowed_x_handles` and `from_date` of `x_search`, are passed on from Chat.
- To charge another price for profiles than twice the one of a post, set `x_search_profile` in the
  channel's tooling beside `x_search`.

## `max_uses` of a Claude web search

Claude Code sends `max_uses` with its web search. The limit reaches the provider where one exists:

| Upstream | Effect of `max_uses` |
| --- | --- |
| Claude Messages | forwarded unchanged |
| Responses API | becomes `max_tool_calls` |
| xAI | becomes `max_turns`, a limit on rounds; one round may hold several searches |
| OpenRouter Chat | becomes `parameters.max_uses` of `openrouter:web_search` |
| gateway MCP tool that replaces the search | enforced by the gateway |
| any other Chat upstream | **not enforced**: these APIs have no such field |

The request is not refused in the last case, because clients send the field routinely and the
provider may search fewer times anyway. The charge follows the table above, so an operator who needs
a hard limit should use a channel with one of the other upstreams.

## What the caller sees

Chat callers receive the members with which a provider explains such an answer, buffered and
streamed: Groq's `executed_tools`, Zhipu's top-level `web_search`, and OpenRouter's
`reasoning_details` and citation `content`. They are not sent to a provider when a client returns
them with the history, except `reasoning_details` to OpenRouter, which signed reasoning needs in the
next round of a tool call. The cost that a provider reports in `usage` stays in the operator's log.

## Google's tools on Gemini and Vertex AI

Gemini models on the native `Gemini` and `Vertex AI` channels run these tools for callers of all
three API formats, buffered and streamed:

| Google tool | Chat Completions | Responses | Claude Messages | Price name | Charged |
| --- | --- | --- | --- | --- | --- |
| Google Search | `web_search_options`, `web_search`, `google_search` | `web_search*` | `web_search_*` | `web_search` | by query; Gemini 2: by grounded prompt |
| Web Grounding for Enterprise (Vertex AI only) | `enterprise_web_search` | same | same | `web_grounding_enterprise` | as above |
| Google Maps | `google_maps` | same | same | `google_maps_grounding` | as above, at least four queries |
| Code execution | `code_interpreter`, `code_execution` | `code_interpreter` | `code_execution_*` | `code_execution` | tokens only |
| URL context | `url_context` | same | `web_fetch_*` | `url_context` | tokens only |

- **Default prices.** $14 per 1,000 queries of any of these searches. For Gemini 2, per 1,000
  grounded prompts: $35 for Google Search, $45 for enterprise search and $25 for Google Maps.
- **Charge.** The different `webSearchQueries` of the answer and one more, because Google may leave
  one out. Five queries of each search tool are reserved (one prompt for Gemini 2). An answer
  without a usage receipt is charged at least one use of each priced tool, at most the reservation,
  with the reason `google_tool_receipt_missing`. `toolUsePromptTokenCount` is charged as input.
- **Sources** arrive as `url_citation` annotations (Chat, Responses) or `web_search_result_location`
  citations (Claude), after the text they belong to. Google returns no page text, so `cited_text`
  and the encrypted members are empty. The queries arrive as `web_search_calls`, `web_search_call`
  items or `server_tool_use` blocks, and executed code as `code_execution_calls` (Chat) or
  `code_execution_tool_result` blocks (Claude). A Responses client gets the text of the answer
  without the code. Fetched pages have no item of their own.
- **Refused with `400`** before anything is sent: a model without a documented search, an image
  model, functions beside one of these tools, code execution beside a search on Vertex AI,
  `allowed_domains`, `blocked_domains` outside Vertex AI, and a Claude `container`.
- **Left out:** a Responses `web_search` beside functions, which Codex declares on every request,
  unless `tool_choice` names it (then `400`).
- **Not enforced:** `max_uses` and a `tool_choice` that demands a search; Google has no such field.
- A gateway MCP tool that serves the search keeps its priority.

## Tests

- `relay/controller/google_tools_http_test.go`: Google's tools in every format, charges and refusals.
- `relay/controller/chat_hosted_tool_test.go`: charge of every provider, buffered and streamed.
- `relay/controller/chat_hosted_tool_policy_test.go`: refusals, operator prices, unknown providers,
  broken answers, reservations and OpenRouter.
- `relay/controller/chat_hosted_tool_wire_test.go`: settings on the wire, converted Claude searches,
  gateway tool loops and retries.
- `relay/controller/automatic_search_billing_test.go`: Baichuan's automatic and requested searches.
- `relay/controller/xai_search_test.go`: xAI's tools in all three formats.
- `relay/controller/chat_provider_fields_test.go`: members of the answer that explain a tool.
- `relay/controller/provider_search_fields_test.go`: searches of Bailian, iFlytek, SiliconFlow and StepFun.
