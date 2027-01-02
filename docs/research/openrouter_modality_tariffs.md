# OpenRouter modality-specific tariff qualification

The remaining non-simple model tariffs were checked against the public
[model API](https://openrouter.ai/api/v1/models), each exact model's
`/api/v1/models/{author}/{slug}/endpoints` listing, and published
[usage](https://openrouter.ai/docs/api_reference/overview) and
[cache accounting](https://openrouter.ai/docs/guides/best-practices/prompt-caching)
contracts. Prices here are USD per million tokens unless otherwise stated.
No live inference or paid access was used.

| Model | Text input / output / cache read | Distinct dimension and gateway result |
| --- | --- | --- |
| [Gemini 2.5 Flash Image](https://openrouter.ai/google/gemini-2.5-flash-image) | .30 / 2.50 / .03 | Image output $30/M; explicit text cache write .30 + .083333333 storage, corrected. |
| [Gemini 3 Pro Image](https://openrouter.ai/google/gemini-3-pro-image) | 2 / 12 / .20 | Image output $120/M; explicit text cache write 2 + .375 storage, corrected. |
| [Gemini 3.1 Flash Image](https://openrouter.ai/google/gemini-3.1-flash-image) | .50 / 3 / unpublished | Image output $60/M; no separate cache tariff published, no invented price. |
| [GPT-5.4 Image 2](https://openrouter.ai/openai/gpt-5.4-image-2) | 8 / 15 / 2 | Image output $30/M. Existing text prices match; image output dimension separate. |
| [Lyria 3 Clip](https://openrouter.ai/google/lyria-3-clip-preview) | not token-priced | $0.04 per generated result; matched per-call tariff, existing single-generation request guard. |
| [Lyria 3 Pro](https://openrouter.ai/google/lyria-3-pro-preview) | not token-priced | $0.08 per generated result; matched per-call tariff, existing single-generation request guard. |
| [GPT Audio](https://openrouter.ai/openai/gpt-audio) | 2.5 / 10 / unpublished | Audio input $32/M and output $64/M; matched token pricing and typed receipt arithmetic. |
| [GPT Audio Mini](https://openrouter.ai/openai/gpt-audio-mini) | .6 / 2.4 / unpublished | Audio input $.6/M and output $2.4/M; matched token pricing and typed receipt arithmetic. |
| [Voxtral Small 24B](https://openrouter.ai/mistralai/voxtral-small-24b-2507) | .10 / .30 / .01 | Audio input $100/M per host endpoint (not Mistral native price); matched typed receipt arithmetic. |

Four image-output models have distinct published image-output token tariffs,
but the gateway's current generic `UsageCompletionTokensDetails` lacks an
image-output token field, and the catalog's `ImagePricingConfig` expresses
per-image/megapixel or input multipliers, not an output token tariff. The
OpenRouter cost observer floors actual settlement when provider usage.cost
is returned; it does not prove complete admission or a missing-receipt
fallback. The existing text-input/output prices are not substitutes for
image-output tariffs. The separate image feature needs typed output token
receipt and pricing, bounded image request quote, correct response contract
for chat and native image paths, and missing-receipt tests before exposing
new image IDs or claiming exact full support. This audit does not change
routing or instrument paid image requests.

All 21 presently listed flat-model explicit audio configurations were also
checked (19 audio-input configurations, two audio input/output). The exact
regression table in `modality_tariffs_test.go` checks host prices and
multipliers, including the current standard global Google tariff rather than
the Flex/regional price. Where standard Google input/cache audio prices
equal text, existing receipt pricing agrees. Four Google premium-audio
models (Gemini 2.5 Flash Lite, Gemini 3 Flash Preview, Gemini 3.1 Flash Lite,
Gemini 3.5 Flash) publish a distinct cached audio rate (.03, .10, .05, .30)
that the current generic OpenRouter receipt has no reliable audio-cache split
for. The gateway conservatively bills at the audio price, not an inferred
discount, until a typed receipt and route-specific audio-cache tariff are
qualified. Other catalog entries advertise audio input but do not publish a
separate audio price; existing fallback is not asserted as verified distinct
audio pricing.

The current model and standard endpoint catalogs publish no separate
cache-storage rate for Gemini 4 Hydrogen, Gemini 4 Neon, and Gemini Flash
latest (current target is Helium). Remove their stale storage premium;
normal input remains billable, and the provider-reported cost floor is
unchanged. Explicit provider-specific administrator overrides and existing
channel configuration remain untouched.
