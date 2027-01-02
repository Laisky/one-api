# DeepSeek model defaults

Verified against the official documentation on **2027-01-02**. This update refreshes source metadata and preserves complete source pricing schedules when loading channel defaults. It does not migrate live channel settings or billing records.

## API names

`deepseek-flash` is the recommended name for **DeepSeek-V4.1-Flash-1214**. The December 14 upgrade changes neither the API identifier nor the published Flash rates.
`deepseek-v4-flash` and `deepseek-v4-flash-vision-exp` remain temporarily accepted compatibility aliases,
but their former models are retired. All three names have the same current
Flash prices, text/image input support, 1,048,576-token context limit, and
393,216-token maximum output. The `file` modality denotes uploaded **image**
references, not arbitrary document ingestion. Images are billed using upstream
prompt-token usage. Pre-consume estimation conservatively reserves up to **1024
tokens per image** for every Flash alias without downloading image dimensions.
This is not a fixed final image charge: upstream usage, including cache hits,
remains authoritative. There is no image-generation price.

`deepseek-v4-pro` currently serves **DeepSeek-V4-Pro-0813**, with text input only
and the same context/output limits. The September 14 Pro-to-Flash migration was canceled; Pro remains a separate model with Pro prices.

The provider announced discontinuation of `deepseek-chat` and `deepseek-reasoner` for July 24, 2026. They remain excluded from the default catalog. Existing user channel mappings and generic compatibility paths are unchanged; this update neither rewrites legacy identifiers nor silently enables thinking for legacy chat requests. On 2026-12-22 the API still answered both names as `deepseek-flash` (`deepseek-chat` without, `deepseek-reasoner` with thinking), so a channel that still uses one of them is charged the Flash price. Move such channels to `deepseek-flash`: DeepSeek can end the names at any time.

## Current token prices

The official English rate card prints **$ per million tokens** without a currency code in the inspected table. The existing gateway ratios are denominated in USD; this update introduces no FX assumption, ratio change, retail price decision, or recalculation of settled usage. The provider amounts below match the existing numeric defaults and are informational.

| Model | Period | Cache-miss input | Cache-hit input | Output |
| --- | --- | ---: | ---: | ---: |
| Flash and its aliases | Off-peak | 0.15 | 0.003 | 0.60 |
| Flash and its aliases | Peak | 0.30 | 0.006 | 1.20 |
| Pro | Off-peak | 0.66 | 0.022 | 1.98 |
| Pro | Peak | 1.32 | 0.044 | 3.96 |

Peak hours are **01:00–04:00 and 06:00–10:00 UTC, Monday–Friday**, excluding Chinese public holidays. All remaining hours, including every weekend and Chinese public holidays in full, are off-peak; adjusted working weekends do not become peak days.

The gateway uses half-open clock/date ranges (inclusive start, exclusive end)
and selects rates by request start time. These are existing gateway conventions;
the inspected provider table does not specify endpoint inclusivity or whether
request start or settlement selects a rate. Base ratios are current off-peak
defaults.

Calendar coverage is explicitly **2026 and 2027**. The reviewed source fixture uses
the published full holiday leave ranges. Beyond 2027, existing weekday/weekend
pricing continues without reviewed holiday exceptions; this is an unqualified
calendar fallback, not a claim that later years have no holidays or that their
holiday rates are correct. A new official calendar review is required before
claiming later-year holiday accuracy. No future dates, rates, truncation or
request-rejection policy are invented by this cleanup.

The Flash rates above take effect at **2026-09-10 04:00 UTC** (12:00 Beijing time).
Before that instant, the immediately preceding Flash defaults are retained:
**0.22 / 0.007 / 0.66** off-peak and **0.44 / 0.014 / 1.32** peak, ordered as
cache-miss input / cache-hit input / output. This preserves the announced boundary
and in-flight request accounting; it is not a complete archive of earlier prices.
The preceding rates come from the pre-update defaults at commit `e000b8eb`.

## Pricing snapshots and history

The Flash cutover day is partitioned into the preceding price era before
04:00 UTC and the current era afterward; recurring current rules begin September
11. This removes cross-era overlap while preserving all selected prices and
historical request-start replay. Holiday > peak > off-peak first-match ordering
within one era is intentional; these are alternatives, not stacked discounts.
Expired windows remain necessary historical data and must not be deleted merely
because the wall clock has advanced.

The channel Load Default response now exports all fields in the persisted
pricing schema, including cache tariffs, tiers, unit/media prices and ordered
nested schedules. Saving that response no longer drops the tariff's schedules.
Provider capabilities/provenance and request-specific video quotes remain outside
that schema. Existing saved channel snapshots and intentional custom overrides
are not automatically refreshed: there is no provenance that safely distinguishes
a copied default from a custom tariff. No past charge, balance or refund changes.

For plain local token overrides, the Models display now follows the local cache
and schedule selection used by billing. Native media/unit display remains on its
existing path. Broader pre-existing inherited tier/cache-write display behavior
for other providers is outside the four DeepSeek model cases qualified here.
The Modern pricing modal groups valid expired schedules under a collapsed
Historical pricing section without changing, sorting or removing rules; current,
upcoming and unresolved/invalid schedules remain visible.

## Gateway capability boundary

Both upstream models support Chat Completions, native Responses and Anthropic
formats, JSON output and function tools. The gateway retains its existing
Chat Completions, Responses routing/conversion and Claude Messages conversion;
this refresh adds no API family or native tool integration. Upstream base URLs
are `https://api.deepseek.com` (OpenAI format) and
`https://api.deepseek.com/anthropic` (Anthropic format); this is not a change to
saved channel URLs.

Flash supports JPEG, PNG, GIF and WebP images; Pro is text-only. The Models page
metadata and Modern capability controls distinguish the current API names from
historical or other providers' DeepSeek model identifiers. The two Flash aliases
are compatibility routes to the same model, not separate current releases.

The Modern UI exposes function tools, reasoning effort and Flash vision. Its
generic Anthropic budget-based thinking toggle remains unavailable for these
native names: omitting `thinking` does not disable DeepSeek's default thinking.
Use an API request with an explicit `thinking.type` when switching modes; no
request-builder or saved playground default is changed by this refresh.

Thinking is enabled by default with effort `high`; explicitly disable it with
`thinking.type=disabled`. Reasoning aliases remain `minimal`/`low` to `low`,
`medium`/`high`/`xhigh` to `high`, and `max`/`ultra` to `max`. Temperature and
frequency/presence penalties have no effect in thinking mode. Sampling details,
especially `top_p`, are model-specific and remain provider-validated. Forced
`required` or named tool choice is unsupported in thinking mode. JSON mode also
requires an instruction to produce JSON. Output defaults depend on thinking and
effort; the 393,216-token limit is a ceiling, and input plus output must fit the
context. These are upstream constraints, not newly imposed local defaults.

Native Responses is stateless upstream: persisted conversations,
`previous_response_id`, `store`, and `background` are unsupported. Pro supports
upstream `web_search`, while Flash ignores it. The gateway's current default
built-in policy remains empty and does not advertise this as an enabled or free
native integration; user function tools retain their existing behavior. Beta
prefix completion and non-thinking FIM (4K output) are upstream features, not
newly qualified gateway capabilities in this change.

## Replayed history contract

DeepSeek validates whole-conversation structure before it looks at the prompt.
Two rules decide whether replayed agent history is accepted at all, both verified
live against `deepseek-flash` on 2026-09-18:

- Every `tool_call_id` in an assistant message must be answered by one of the tool
  messages directly following it, even when that assistant message is the last one
  (OpenAI accepts that as a prefill; DeepSeek answers `An assistant message with
  'tool_calls' must be followed by tool messages responding to each 'tool_call_id'`).
  IDs must also be unique inside one `tool_calls` array.
- Thinking mode is the default, and every assistant message positioned after the
  last `user` message must carry a `reasoning_content` field unless it carries
  `tool_calls`; an empty string satisfies it. A missing field fails with
  ``The `reasoning_content` in the thinking mode must be passed back to the API``,
  whether or not the conversation uses tools. Earlier turns are exempt.

`deepseekcompat.EnforceHistoryContract` repairs both without inventing tool results
or overwriting replayed thinking, and runs on every DeepSeek-contract path
(dedicated channel, Claude Messages conversion, and the Responses -> Chat
fallback). `relay/adaptor/openai` carries the live suite that pins this against the
real endpoint; it is skipped unless a key is supplied:

```sh
ONEAPI_DEEPSEEK_LIVE_KEY=sk-... go test ./relay/adaptor/openai/ -run DeepSeekLive -v
```

## Verification

Run with the repository's required Go toolchain:

```sh
go test -race ./relay/adaptor/deepseek ./relay/adaptor/openai ./relay/controller ./relay/model ./relay/tooling ./relay/pricing
go test -race ./...
```

Tests cover the catalog and aliases, modalities, unsupported capabilities,
reasoning aliases, both pricing resolution paths, all UTC peak boundaries,
weekends, holidays, caller timezones, the Flash transition and canceled Pro transition without mutating defaults. Catalog regressions pin the October 17 Flash version while retaining aliases and the distinct Pro release.
`TestDeepSeekReviewPricingNotice` additionally checks final quota calculation for
cache misses, cache hits, output-only and mixed usage, including the nanosecond
before, exact instant of, and nanosecond after both Beijing-noon changes.
Behavioral review regressions also cover native routing, every Flash image source,
no-fetch reservations, actual-usage final charging, validating JSON boundaries,
all alias sampling paths, and unsupported built-ins versus user function tools.
Qualify the affected packages with the commands above; see `docs/ci-testing.md` for automatic versus manual coverage.

## Official sources

- [Release notes](https://api-docs.deepseek.com/updates/)
- [Chat Completions API](https://api-docs.deepseek.com/api/create-chat-completion/)
- [Models and pricing](https://api-docs.deepseek.com/quick_start/pricing/)
- [Thinking mode](https://api-docs.deepseek.com/guides/thinking_mode/)
- [Vision](https://api-docs.deepseek.com/guides/vision/)
- [Responses API](https://api-docs.deepseek.com/guides/responses_api/)
- [Current Responses API reference](https://api-docs.deepseek.com/api/create-response/)
