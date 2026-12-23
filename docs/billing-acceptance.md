# Billing acceptance

Use reviewed synthetic tariffs and receipts. Never send live provider traffic
or use production credentials for these checks. Expected charges in tests must
come from fixture arithmetic, not the pricing resolver being tested.

## Run the gates

```sh
make test-quick                         # Formatting and essential unit tests
make test-billing                       # Required bounded loopback smoke
go test -count=1 ./relay/pricing ./relay/quota
go test -count=1 ./controller -run '^(TestGeminiLive|TestModelsDisplay|TestGetModelsDisplay|TestModelDisplay)'
go test -count=1 ./relay/controller    # HTTP/streaming relay regression cases
```

The smoke gate verifies that the named tests actually ran, rejects missing and
skipped tests, and keeps discovery/results under `.test-results/billing-smoke`.
It runs on the existing Go guardrail runner after vet, with no extra runner,
provider connection, or database service. A terminal success here is not
repository-wide qualification; use the manual qualification in
[CI testing](ci-testing.md) for the heavier suites.

## Recorded provider traffic

`TestE2ETape` and `TestE2ETapeSocket` replay what real providers answered. A tape in
`router/testdata/tapes` holds the requests that a provider accepted and its complete
answers. The replay sends the same client request through the shipped router and requires:

- **The same provider request.** The gateway still sends what the provider accepted.
- **The same client answer.** Identifiers and times are numbered, so a wrong reference fails.
- **The published price.** The charge is the provider's own receipt times the price that the
  test states, without the gateway's pricing code.

| Provider | Recorded |
| --- | --- |
| OpenAI, Anthropic, Vertex AI, xAI, Groq, DeepSeek, Cohere, Zhipu, Moonshot, Fireworks, OpenRouter, Cloudflare | Text, a two-step tool loop and an unknown model, in Chat, Responses and Messages, buffered and streamed |
| OpenAI, Anthropic | Hosted web search; a written and then read 1-hour prompt cache (Anthropic) |
| OpenAI, Vertex AI, Cohere, Cloudflare | Embeddings, and rerank (Cohere) |
| OpenAI, Vertex AI | WebSocket sessions: Responses with a continued turn, Realtime, GPT-Live, Gemini Live |

Replaying needs no network and is part of `make test-billing`. Recording sends real requests
and costs money, about 0.05 USD for everything, so only do it on purpose:

```sh
# keys.json: {"openai": {"key": "...", "config": {}}, ...}; keep it outside the repository
ONEAPI_TAPE_KEYS=/secure/keys.json go test ./router -count=1 -run 'TestE2ETape/^openai$/^chat$'
# After an intended change of a client answer, without a network:
ONEAPI_TAPE_UPDATE=1 go test ./router -count=1 -run TestE2ETape
```

The recorder stores no request header and replaces the key and the account names of the
channel. Read the diff of a new tape before you commit it.

## What the cases prove

| Area | Representative tests | Boundaries of the evidence |
| --- | --- | --- |
| Published pricing, persisted channel overrides, tier thresholds, time-window precedence | `TestGeminiLiveTariffMatrix`, `TestGeminiLiveTextTierSettlement`, `TestComputeTimeWindowUsesStartTime`, `TestApplyTimeWindowOverlayMatchesFirstMatch` | Loopback Live exercises Vertex and Gemini Developer fixtures. The window resolver uses explicit fixture times; these cases do not simulate midnight during an active socket or validate current provider catalogs. |
| Text/cache pricing | `TestModelsDisplayTokenTariffsMatchRelayCharge`, `TestModelsDisplayCacheWritesMatchRelayCharge`, `TestModelsDisplayOmittedCacheWritePricesMatchRelayCharge`, `TestTierAdmissionCacheBudget` | Admission math and display/relay agreement, not every cache TTL and provider receipt-shape combination. |
| Embeddings, media, per-call tariffs | `TestModelsDisplayEmbeddingMatchesRelayCharge`, `TestModelsDisplayMediaTariffsMatchRelayCharge`, `TestModelsDisplayRerankTariffsMatchRelayCharge`, `TestEstimateEmbeddingAdmissionUsesEffectiveWindowTariff` | Representative provider and override paths, not every model/endpoint combination. |
| Forwarding, funding, closing and reconciliation | `TestGeminiLiveTextTierSettlement`, `TestGeminiLiveTextTierTopUp`, `TestGeminiLiveModalityTransitionsFundBeforeDispatch`, `TestGeminiLiveNewModalityRefusedBeforeDispatch`, `TestGeminiLiveIncompleteTariffSettlement`, `TestGeminiLiveBudgetDelayedDuplicateReceiptSettlesOnce` | Real loopback WebSockets and SQLite, with middleware outputs seeded by the harness; not an external provider or production ingress test. The tier tests use file-backed SQLite. Other HTTP/streaming behavior is covered by the relay suite, not by this smoke. |
| MCP discovery and round funding | `TestClaudeDiscoveryConvertedRounds`, `TestSecurityDeferredToolNativeToConvertedRetry`, `TestHeliumMCPFirstRoundCredit`, `TestHeliumMCPNativeRelay` | Check the selected provider format, local call count and finite balances. A 9,000-unit balance funds one 2,048-token Helium allowance. At 12,000 units a second full allowance must fail before dispatch, leaving only the first receipt's 18-unit charge. |
| Converted Claude discovery | `TestClaudeDiscoveryOwnership`, `TestConvertedClaudeDiscoveryContract`, `TestMCPArgumentPrecision` | A disabled tool cannot run. A rewritten name still selects its own server after a schema retry. Compare large IDs as raw integer tokens at the MCP server. |
| Native Google tool history | `TestGeminiDeveloperToolHistory`, `TestVertexContinuationNativeResponses`, `TestHeliumMCPNativeRelay` | Check signed parallel calls, IDs, native function results, incomplete turns and final charges. Developer and Vertex have separate wire expectations. |
| Media on later rounds | `TestHeliumMCPMediaReplayAdmission`, `TestMCPNativeGoogleAudioReceipts` | Reuse the opening count for the same prepared prompt. Recount when history or the tool schema changes. If the second count fails or either balance is short, keep the first receipt and stop before generation two. |
| Google admission | `TestHeliumRelayContract`, `TestGeminiCompatibleChatNestedEffortWire` | Verify mapped limits, reasoning, service tier, search declarations, stream modes and zero spend on invalid inputs. |
| Free groups, finite/unlimited tokens and concurrency | `TestTierAdmissionFreeGroupNeedsNoOutputBound`, `TestGeminiLiveBudgetPreservesFreeGroups`, `TestGeminiLiveBudgetUnlimitedTokenUsesUserBalance`, `TestGeminiLiveBoundedImageConcurrentSessionsCannotOversubscribe` | Selected quota boundaries; database backends and full race qualification remain separate. |
| Customer-visible prices | `TestGetModelsDisplayVertexLiveTierPrices`, `TestGetModelsDisplayWindowTiersMatchBilling`, `TestModelsDisplayAliasPricingMatchesRelayCharge`, and the display/relay tests above | Parity for those fixtures, not a claim about every quote or operator readiness surface. |

### Compatibility and rollout for Gemini Helium

The Developer API routes cap foreground output at 65,536 tokens. Vertex uses
32,768 until the relay can recover paid long-output receipts. Compatible Chat
and Responses use the Standard tariff. Omitting an output limit selects the
configured default within that cap. The first reservation can therefore reject
a short balance with HTTP 403 before generation. Responses clients using a
negative `max_output_tokens` sentinel must omit that field instead. Helium Chat
accepts omitted, zero and one for `n` and rejects other counts.

Direct Claude can defer tool discovery. Converted non-streaming discovery
sends eligible local schemas in the prompt, so catalog size affects input
tokens. Hosted search without a local replacement returns HTTP 400 on
Helium, including the dated OpenAI search types. A provider returning a
completed tool call after `tool_choice: {"type":"none"}` receives no local
execution. The client receives HTTP 502 and accepted usage remains billable.

The media fixture uses 10,000 input tokens and two output tokens per receipt
at one quota unit per token. An owner or token with 15,000 units funds one
generation and pays 10,002. When both hold 40,000 units, two generations cost
20,004. A failed second count retains only 10,002. Verify both balances, the
request-cost row and a single local call. No database migration is required.

### Vertex Live text-output regression

The loopback fixture stores a channel entry with text input at 1 quota/token
and no base text-output rate. Audio input/output multipliers 2 and 2 give a
conservative fallback of 4 quota per output token. At 50 input tokens the
configured tier applies, inclusive.

| Receipt | Configured completion multiplier | Expected charge |
| --- | ---: | ---: |
| 100 in / 100 out | 10 | 1,100 exact; previously 500 |
| 100 in / 100 out | 2 | 300 exact; previously 500 |
| 100 in / 100 out | 4 | 500 exact; previously marked an estimate |
| 50 in / 100 out | 10 | 1,050 exact; previously 450 |
| 40 in / 100 out | 10 | 440 using the fallback; unchanged |
| 100 in / 100 out | no tier | 500 using the fallback; unchanged |

The fixture checks the forwarded request, the quota already held when it
arrives upstream, equal final deductions for the user and finite token,
refund of the unused hold, one consume log, and whether that log correctly
attributes any estimated price. A public catalog test verifies that the known
Live-only Vertex model shows USD 8 per million text output tokens at the base
rate and USD 20 per million for the authored tier. The successive-tier case additionally
observes a larger durable hold before the video input reaches the provider.
A balance one unit short of the initial hold is refused before an upstream
connection, both for a short user balance and a short finite-token balance;
neither rejection leaves a partial debit or a consume log.

For future billing changes, add the smallest case that reproduces a real
mismatch, show it fails on unchanged code, and retain a control that should
not change. Add one wire/ledger check when request dispatch, funding or
settlement changes, rather than replicating every pricing-table row through
the transport.
