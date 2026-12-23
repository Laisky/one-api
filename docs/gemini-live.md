# Gemini Live: native conversations and receipt-based billing

Developer API research date: **2026-09-18**. Vertex transport review:
**2026-09-19**. This extends `gemini-models-20260918.md`. Native Live sessions
use a separate WebSocket transport, not REST generation.

## Public contract

Connect to `GET /v1/realtime?model=gemini-3.8-live` or a configured model/alias,
using an ordinary **one-api** bearer token. Native Gemini, Gemini
OpenAI-compatible, and Vertex AI channels expose this endpoint. Normal
authentication, token model permissions, channel selection, model mapping, quota
reservations and durable settlement remain in the existing request path.
Channels with an explicit endpoint allowlist must add `realtime`; existing
operator-owned restrictions are not overwritten.

The frames are **Gemini-native JSON, not OpenAI Realtime events**. Reusing the
`/v1/realtime` route does not make OpenAI's `session.update`, `response.create`,
or `input_audio_buffer.append` valid Gemini operations. The channel selects the
wire protocol, even when its other endpoints are OpenAI-compatible.

The first frame is `setup`. Its model is pinned to the model authorized and
mapped during the HTTP handshake. The caller can supply the public alias or the
bound model, but cannot change the model inside an established connection.
Wait for Google's `setupComplete` before sending conversation frames.

```json
{"setup":{"model":"gemini-3.8-live","generationConfig":{"responseModalities":["AUDIO"]},"inputAudioTranscription":{},"outputAudioTranscription":{}}}
```

Send text as a native realtime input:

```json
{"realtimeInput":{"text":"Hello. Please introduce yourself."}}
```

Send PCM audio as base64 inside JSON, not as raw binary audio frames:

```json
{"realtimeInput":{"audio":{"mimeType":"audio/pcm;rate=16000","data":"BASE64_PCM16_MONO"}}}
```

Use `audioStreamEnd` when input stops. Receive native audio parts, transcripts,
interruption/turn-completion events, function calls, cancellations and `goAway`.
The 3.8 server audio format is PCM16 mono at 24 kHz; input PCM is normally 16 kHz.
For those models, text responses are audio transcriptions, not a request for
`TEXT` response modality. Preserve client playback cancellation on `interrupted`.
Other configured native models may request their own `TEXT` response modality.

For `gemini-3.8-live-extended-thinking`, `generationConfig.thinkingConfig`
accepts `thinkingLevel: "LOW"`, `"MEDIUM"`, or `"HIGH"`, and for `gemini-live-1` and
`gemini-4-live` also `"MINIMAL"`. The ordinary 3.8 model
thinks automatically and rejects a configurable thinking level. Other configured
models retain their own native thinking settings instead of inheriting those
3.8-specific restrictions. `gemini-3.5-transcribe-live` and `gemini-transcribe-live-1`
answer with `inputTranscription` only: `responseModalities` defaults to `["TEXT"]` for
them, and `AUDIO` is refused. Do not interpret an `IN_PROGRESS` interaction as
finished simply because the model completed a short spoken acknowledgement.
Background function calls and later speech must continue to flow; `IDLE` ends
the interaction.

### Setup and message fields

Every field that Google documents for `BidiGenerateContent` on either platform is
forwarded, in `lowerCamelCase` or `snake_case`. A field that is not documented is refused,
because a new field could change what a session costs. The close reason then names it, for
example `gemini_live_invalid_setup: setup.generationConfig.foo is not a documented Live
field`. Whether a field works depends on the model and the platform: Google rejects a
setup it does not support, and the caller gets `gemini_live_setup_rejected: provider close
code 1007` with close code `1008` (another provider code gives `1013`, try again later).

These documented fields are refused:

| Field | Reason |
| --- | --- |
| `generationConfig.modelSelectionConfig`, `modelConfig`, `routingConfig` | They can select a model with other prices. |
| `generationConfig.candidateCount` above 1 | A Live turn has one answer. |
| `generationConfig.responseLogprobs`, `logprobs`, `responseMimeType`, `responseSchema`, `responseJsonSchema`, `stopSequences`, `skipResponseCache`, `audioTimestamp` | The Live API does not support them. |
| `tools` with `computerUse`, `fileSearch`, `mcpServers`, `exaAiSearch`, `parallelAiSearch` | No receipt or price exists for them. Declare a function instead. |

`contextUpdate` can replace the system instruction and the tools of a running session. The
new tools pass the same checks as those of the setup. A result of a function call can be
sent in parts: the call stays open while `willContinue` is true, and `scheduling` is
forwarded.

`avatarConfig` with the response modality `VIDEO` needs a price for generated video
(`video.output_token_ratio`), which `gemini-3.8-live` on Vertex AI has. Google sends the
avatar's picture for the whole session, but its receipts contain only the video of the
turns, at 6,192 tokens per second. The gateway charges the same:

- Video between turns is forwarded, costs nothing and reserves nothing. A session that ends
  after a receipt costs exactly its receipts.
- During a turn the budget covers the video that has arrived and 10 seconds more. The length
  comes from the timestamps in the MP4 fragments. If they cannot be read, the time that has
  passed counts, and for a burst the bitrate (`videoBitrateBps`, else 8 Mbit/s).
- A turn begins with Google's empty `serverContent` frame or with the first sound after
  silence, and ends with `turnComplete` or `interrupted`. While the avatar waits in silence,
  such as for the result of a function, the length grows by at most 5 seconds.
- A session that breaks during a turn costs the video that this turn has sent.

### Tools that Google runs

`googleSearch`, `enterpriseWebSearch`, `googleMaps`, `codeExecution`, `urlContext` and
`retrieval` can be declared in `setup.tools` and in `contextUpdate`, together with
`functionDeclarations`. They follow the tool settings of the channel, exactly like the
hosted tools of the REST endpoints: a tool outside the whitelist is refused, the channel's
own price precedes the default one, and tool charges are not multiplied by the group ratio.

| Tool | Name in the channel's tool settings | Gemini 3 and later | Gemini 2 |
| --- | --- | --- | --- |
| Google Search | `web_search` (on Vertex AI also `google_search_grounding`) | $14 per 1,000 queries | $35 per 1,000 grounded turns |
| Web Grounding for Enterprise (Vertex AI) | `web_grounding_enterprise` | $14 per 1,000 queries | $45 per 1,000 grounded turns |
| Google Maps | `google_maps_grounding` | $14 per 1,000 queries | $25 per 1,000 grounded turns |
| Own data, `retrieval` (Vertex AI) | `grounding_with_your_data` | $2.50 per 1,000 grounded turns | $2.50 per 1,000 grounded turns |
| Code execution, URL context | `code_execution`, `url_context` | tokens only | tokens only |

- `retrieval` reads data stores of the channel's own Google project. It is therefore
  refused until the operator puts it on the whitelist or gives it a price.
- A tool without a price is refused in the setup, such as `enterpriseWebSearch` on a
  Developer API channel. Google's free allowance is never assumed.
- Google does not report the exact number of billed queries, so the count is an upper
  bound. A turn that searched costs its unique reported queries **plus one**, because
  queries whose results were not cited are billed but not reported. A turn that used Maps
  costs at least four queries, because Maps reports none. Repeated metadata is counted once.
- When the receipt of a turn never arrives, every declared tool with a price is charged at
  least once for it.
- The budget covers five queries of each declared search tool (one use for Gemini 2) and
  the tokens of their results before a turn can start.
- The consume log lists the tools like those of the REST endpoints. Its metadata also has
  `realtime_hosted_tools`, `realtime_hosted_tools_quota` and, for searches,
  `realtime_hosted_tools_upper_bound: "unreported_search_queries"`.

### Session lifetime and resumption

The gateway does not limit a session as long as the balance covers its next turn; a safety
limit ends a connection after 24 hours. Google's own limits are much shorter: one connection
lasts about 10 minutes for the 3.8 models, and a session without
`contextWindowCompression` ends after 15 minutes of audio or 2 minutes of video. Google
announces the end of a connection with `goAway`.

To continue a conversation on a new connection, ask for handles in the first setup:

```json
{"setup":{"model":"gemini-3.8-live","generationConfig":{"responseModalities":["AUDIO"]},"sessionResumption":{},"contextWindowCompression":{"slidingWindow":{}}}}
```

The server then sends `sessionResumptionUpdate` messages. Connect again with the last
`newHandle` whose update had `resumable: true`:

```json
{"setup":{"model":"gemini-3.8-live","generationConfig":{"responseModalities":["AUDIO"]},"sessionResumption":{"handle":"oneapi-live-1...."}}}
```

- The handle is not Google's. The gateway encrypts Google's handle together with the
  channel and the size of the conversation. It works only for the same account, the same
  API key and the same requested model, for at most 24 hours (Google keeps a session for
  2 hours on the Developer API). Any other handle, also one from Google itself, is
  refused with `gemini_live_invalid_setup: setup.sessionResumption.handle is not valid for
  this key and model, or has expired`.
- Google keeps the conversation in the project of one channel. When routing selects
  another channel, the gateway connects the caller to the channel of the session if that
  channel still passes all routing checks for this key: group, model, endpoint, status and
  a pinned channel. Otherwise the socket closes with code `1013` and
  `gemini_live_resumption_channel_unavailable`; start a new session then.
- **Set the same `SESSION_SECRET` on all instances.** Without one, an instance uses a
  random key, so its handles work only there and only until it restarts.
- The first turn after a resumption is billed for the whole previous conversation. The
  budget must cover it before the first input is forwarded.

### Developer API and Vertex transport

The Developer API defaults to `v1alpha`, with `v1beta` available through the
existing API-version configuration. It uses the channel's `x-goog-api-key`.
Vertex instead uses the channel's existing `vertex_ai_adc` credential exchange
and sends the resulting OAuth token in `Authorization: Bearer ...`. Neither
backend receives the caller's one-api token, secret-bearing subprotocol, or
caller-supplied URL parameters.

For Vertex, configure `vertex_ai_project_id`, `vertex_ai_adc`, and `region` in
the existing channel configuration. An omitted region defaults to `us-central1`.
An explicit region is honored; the REST adapter's numeric-model-version rule
that selects `global` is not used for Live. Google serves some models in few
locations only: `gemini-3.8-live` (`us-central1`, `us`, `eu`, `asia-south1`),
`gemini-3.5-transcribe-live` (`global`, `us`, `eu`), `gemini-transcribe-live-1`
(`us`, `eu`) and `gemini-3.5-live-translate-preview` (`global`). For these, a
single region is widened to the multi-region that contains it (`us-east4` to
`us`, `europe-west4` to `eu`), and an omitted or unsupported `global` region
selects the first location of the list. A region outside of them is kept, so
that no data leaves it, and Google refuses the session. A `base_url` or an
endpoint URL of the channel switches this off. Google decides whether the
project, location, and model are available to the credential.

The default Vertex endpoint is:

```text
wss://LOCATION-aiplatform.googleapis.com/ws/google.cloud.aiplatform.v1.LlmBidiService/BidiGenerateContent
```

`global` uses `aiplatform.googleapis.com`; `us` and `eu` use
`aiplatform.us.rep.googleapis.com` and `aiplatform.eu.rep.googleapis.com`. Vertex supports
`api_version` values `v1` (default) and `v1beta1`. An administrator-owned
`base_url` or exact `endpoint_urls.realtime` override supports private gateways.
TLS is required except for literal loopback fixtures. Credentials, fragments,
and query parameters are not accepted inside an upstream endpoint URL.

The Vertex setup model is rewritten to the channel-owned resource:

```text
projects/PROJECT/locations/LOCATION/publishers/google/models/MODEL
```

Plain model IDs, `models/` names, authorized aliases, and that exact full
resource are accepted. A client cannot select a different project, location, or
model through `setup` after authentication and mapping.

**The catalog is not an entitlement allowlist.** Vertex model suggestions include
`gemini-3.8-live`; Vertex-native IDs such as `gemini-live-2.5-flash-native-audio`
(retiring on 2026-12-13, so no longer suggested) and other Live IDs remain
routable. Administrator-configured IDs outside the catalog are accepted when
their syntax is safe.
Release stage, project allowlisting, and regional permissions are not checked
by one-api. This does not claim that every listed ID is invocable by every
Google account. Actual upstream HTTP handshake errors, including 401, 403, 404,
and 429, retain their status with a bounded non-secret diagnostic. The relay
never performs a hidden paid-input retry to test another account.

### End-to-end probe

`cmd/test` drives this endpoint against a running server and a real configured
Google channel:

```bash
API_BASE=http://127.0.0.1:3000 API_TOKEN=sk-... go run ./cmd/test live
```

`--api-base` and `API_BASE` accept HTTP(S) or WS(S) server bases, including a
reverse-proxy base path. WS maps to HTTP and WSS to HTTPS for the REST guard and
consume-log lookup; Live connections still use the corresponding WebSocket
endpoint. Non-loopback bases must use **HTTPS or WSS**. Plaintext HTTP/WS is
accepted only for `localhost` and literal IPv4/IPv6 loopback addresses, so the
local workflow above remains valid. Private-network addresses are not loopback;
use TLS or a loopback tunnel rather than sending a bearer token over a LAN.

The default suite runs `conversation` (two native turns and persisted token
accounting), `thinking` (Extended Thinking plus rejection of a thinking level on
the ordinary model), `setup-guard` (model switch, TEXT modality, undocumented
setup field, missing setup), and `subprotocol` (browser handshake). Select a
subset with `--scenarios`; duplicate names run only once. `--token` works without
`API_TOKEN`. `--verify-billing=false` disables only the conversation settlement
check, not receipt validation. Conversation and thinking scenarios spend real
provider quota; setup-validation scenarios also establish upstream connections.
The default thinking and negative setup scenarios target the named 3.8 models;
they are not a universal feature oracle for every administrator-configured ID.

`--thinking-model` must be non-empty after trimming when `thinking` is selected,
including in the default suite. An empty value fails before any scenario runs;
non-thinking selections do not require this value.

The REST negative test is **opt-in and channel-pinned**. In a mixed deployment,
a third-party bridge may legitimately accept the same model over REST. Supply an
unsuffixed admin API token and the ID of a configured Google channel:

```bash
API_BASE=http://127.0.0.1:3000 API_TOKEN=sk-... \
  go run ./cmd/test live --scenarios rest-guard --rest-channel 42
```

`--rest-channel` uses the existing admin-only token channel suffix for this REST
request only. It does not change the credentials of the Live scenarios. An
explicit `rest-guard` without a channel ID fails argument validation before any
provider work. With `--rest-channel` and no explicit scenario list, all five
scenarios run. Only HTTP **400** with `error.code=unsupported_model_transport`
passes; 401, 403, 404, 429, 5xx and a successful third-party bridge do not pass.

Settlement is matched by the upgrade's `X-Oneapi-Request-Id`, not timestamps,
model names or receipt counts. The token-scoped log search is bounded to 100
pages of 20 rows within the settlement deadline. Model aliases do not become log
filters, and unrelated concurrent sessions cannot satisfy the assertion. A
provisional reservation row is polled; a partially reconciled final row fails.
The probe uses the production receipt decoder to check persisted token totals;
independent hand-calculated vectors in the regression tests check normalization.
It is **not** an independent Google invoice or monetary-price oracle. The
thinking scenario validates lifecycle and receipts, not persisted settlement.

The command is split into options, transport, protocol, scenarios and settlement
files. `IN_PROGRESS` followed by `IDLE` is terminal even without a spoken
`turnComplete`; receipt-before-boundary and receipt-after-boundary orders both
work. Transcripts are limited to a 4 KiB preview, and scenario failures are
returned for the command entry point to log once.

### Browser handshakes and operator trust

Browser clients using subprotocol authentication must also offer a non-secret
protocol, for example `gemini-live` alongside
`openai-insecure-api-key.<ONE_API_TOKEN>`. The upgrade reuses the existing
Realtime negotiation helper: it selects a non-authentication protocol and never
echoes or forwards the authentication protocol to Google. The auth-only case
intentionally selects no protocol and is not a supported browser handshake.
The selected label does not translate Gemini frames into OpenAI events.

`base_url` and `endpoint_urls.realtime` are trusted channel-administrator
configuration. The `/api/channel` management route requires `AdminAuth`;
ordinary relay callers cannot choose an upstream destination through query,
body or forwarded-host headers. Administrators intentionally may configure
private gateways. They must be trusted with both channel keys and server egress:
this feature is **not** a network sandbox for hostile administrators. Restrict
admin access and enforce deployment egress rules when internal destinations must
be prohibited. A Google-host-only restriction would break supported gateways.

## Pricing: keep the backend and modality contracts separate

### One tariff for admission, funding and settlement

Every native Live session is priced by one resolver,
`quota.ResolveLiveTariff`. Admission (`quota.AdmitLiveTariff`, also behind the
channel editor's readiness check and the `/api/models/display` listing), the
per-operation session budget and receipt settlement all consume its result, so
no stage can admit work at one price and settle it at another. It resolves each
modality on its own and records where the price came from:

| Source | Meaning |
| --- | --- |
| `channel` | Stated by the channel's `model_configs` entry (after its active time window). |
| `provider` | Inherited from the provider's verified Live catalog for the same model on the same host. |
| `upper_bound` | A conservative price taken from another priced modality of the same tariff (below). |
| missing | No safe price. Work of that modality is refused before it reaches Google; it is never free. |

The relationships, all relative to the effective (tier- and window-resolved)
text input rate, are:

```text
text_input_rate   = ratio
text_output_rate  = ratio * completion_ratio
audio_input_rate  = ratio * audio.prompt_ratio
audio_output_rate = audio_input_rate * audio.completion_ratio
image_input_rate  = ratio * image.prompt_ratio
video_input_rate  = ratio * image.prompt_ratio
```

`image.prompt_ratio` is the shared image/video **input** multiplier: Google
prices image and video input identically on every Live model.

### Operator tariffs (models without a verified Live price)

Live models without a verified Live catalog entry on their host (for example
`gemini-3.8-live-extended-thinking` on Vertex, or any unlisted ID) use **only**
the channel entry: no provider, global or REST catalog price is inferred,
because a model's REST price is not its Live price. The entry must
state a positive finite `ratio` (text input). Everything else is optional:

- **Text output** (`completion_ratio`) is required because every session
  produces text (thinking, transcripts). Without it, the audio output price is
  used as an upper bound when configured; otherwise the session is refused.
- **Audio** (`audio.prompt_ratio`, `audio.completion_ratio`) prices audio
  input and output. A model that answers only in audio
  (`realtime.RequiresAudioResponse`: the 3.8 Live family, `gemini-live-1`,
  `gemini-4-live`, `gemini-4-live-translate`,
  `gemini-3.1-flash-live-preview`, `gemini-3.5-live-translate-preview`,
  `gemini-live-2.5-flash-native-audio`) is refused at admission without an
  audio output price. For other models a tariff without audio output still
  serves `responseModalities: ["TEXT"]` sessions; an AUDIO setup is closed with
  `gemini_live_unpriceable_input` before it is forwarded, and so is client
  audio without an audio input price.
- **Image/video input** (`image.prompt_ratio`). Without it, image and video
  input bill at the audio input rate as an upper bound; without that either,
  an image or video frame closes the session with
  `gemini_live_unpriceable_input` before it is forwarded. Receipts of work
  already done still settle exactly.

Invalid stored prices (negative, NaN, infinite) and duration-priced audio
(`audio.usd_per_second`) refuse the session with `invalid_realtime_pricing`
before provider work. So does an absent entry or one without a positive
`ratio`: an omitted `ratio` and `"ratio": 0` decode identically, so neither is a
free tariff, whatever media blocks the entry carries. To serve a Live model for
free, set the **group ratio** to 0; that explicit subsidy policy is unchanged.
Earlier releases treated a zero model ratio on these models as free; such
entries now show a Live tariff warning in the channel editor and are refused
until a price is set (no migration rewrites them, because an ambiguous zero is
never assumed to be free).

### Verified provider Live catalogs

A Live-only model that its host's bundled catalog prices is billed at that
host's published Live price; a channel entry overrides it field by field. An
entry that omits `ratio` (including `{"max_tokens": 4096}`) bills the catalog
base, never zero, and an entry's own audio or image multipliers still apply.

- **Gemini Developer API:** the 3.8 Live family, `gemini-live-1`, `gemini-4-live`,
  `gemini-4-live-translate`, `gemini-transcribe-live-1`, `gemini-3.1-flash-live-preview`,
  `gemini-3.5-live-translate-preview` and `gemini-3.5-transcribe-live`. The
  documented visual price of the first four ($1.00 against $0.75 text) is the catalog
  visual rate; entries without a visual price bill image/video at their audio input
  rate (the upper bound).
- **Vertex AI** (`vertexai.VertexLiveModelConfigs`, from the Vertex pricing
  page read 2026-12-09 and 2026-12-22; the per-token prices equal the Developer API's):

  | Model | Text in | Audio in | Image/video in | Text out | Audio out | Avatar video out |
  | --- | ---: | ---: | ---: | ---: | ---: | ---: |
  | `gemini-3.8-live` (regional: us, eu, us-central1, asia-south1) | 0.75 | 3.00 | 1.00 | 4.50 | 12.00 | 1.00 |
  | `gemini-live-2.5-flash-native-audio` (retired by Google on 2026-12-13) | 0.50 | 3.00 | 3.00 | 2.00 | 12.00 | — |
  | `gemini-3.5-live-translate-preview` (global) | — | 3.50 | — | 21.00 | 21.00 | — |
  | `gemini-3.5-transcribe-live` (global, us, eu) | — | 3.50 | — | 21.00 | — | — |
  | `gemini-transcribe-live-1` | — | 2.50 | — | 15.00 | — | — |

  USD per million tokens. Translate and Transcribe publish no text input
  price; their text (setup instructions) bills at the audio input price, the
  highest input rate. The avatar row is `video.output_token_ratio`, so avatar
  output is priced exactly instead of as unattributed output. Other Live IDs
  on Vertex, including `gemini-live-1`, `gemini-4-live`, `gemini-4-live-translate`,
  `gemini-3.8-live-extended-thinking`,
  `gemini-3.1-flash-live-preview` and `gemini-3.5-transcribe-live-preview`,
  have no Vertex price and keep operator tariffs.

### Conservative upper bounds

An upper bound is used only where Google's published Live prices make it one,
within the same model. On every Live model listed at
https://ai.google.dev/gemini-api/docs/pricing and
https://cloud.google.com/vertex-ai/generative-ai/pricing (read 2026-12-09):

- image/video input never costs more than audio input (3.x Live: $1.00 vs
  $3.00; 2.5 and 2.0 Live: $3.00 vs $3.00);
- text output never costs more than audio output ($4.50 vs $12.00; $2.00 vs
  $12.00).

No other bound is assumed: audio has no bound from text or image prices, and a
missing base price has none at all. A charge that used a bound is labelled in
the consume log like other upper-bound charges: `billing_estimated` and
`estimated_charge` are true, `billing_source` is `provider_tokens_upper_bound`
and `billing_estimate_reason` names each bound, for example
`gemini_live_modality_upper_bound:visual_input<audio_input`.

### Settlement of incomplete evidence

Cache or new usage schemas not supported by the receipt decoder remain explicit
metering limitations, not fabricated prices. A receipt that reports usage in a
modality the tariff cannot price (work the budget never forwarded, so only the
provider can introduce it) is not settled as a lower bound: like a missing
receipt it keeps the funded estimate and is labelled `estimated_charge`, with
`realtime_billing_complete: false`. A session the budget stopped for an
unpriced modality records `realtime_budget_refused_unpriced_modality: true`.

### Bundled Gemini Developer API defaults

Published standard paid-tier Developer API prices of `gemini-3.8-live`,
`gemini-3.8-live-extended-thinking`, `gemini-4-live` and `gemini-live-1`,
**USD per million tokens**, as researched on 2026-09-18 and 2026-12-22:

| Bucket | Price | Accounting rule |
| --- | ---: | --- |
| Input text | 0.75 | Includes text context reported by Google. |
| Input audio | 3.00 | Audio retained in conversation history remains audio input. |
| Input image | 1.00 | Input-token charge, not a generated-image fee. |
| Input video | 1.00 | Input-token charge, not a video-output per-second fee. |
| Output text | 4.50 | Includes generated transcription and thinking when reported in this partition. |
| Output audio | 12.00 | Separate from text/transcription output. |

Therefore `audio.completion_ratio` must be **12 / 3 = 4**, not 12 / 4.5.
The latter produced an actual $8/M audio-output charge. The test-only commit
`a2d72a1fa25718a34f8043f0225760fafa59ae10` proved this through `quota.Compute`,
not by repeating the metadata's mistaken multiplier convention. Its image-input
case also exposed an unresolved input price, while text and audio-input controls
passed. Red CI: **35364947351**, packages artifact **10556415885**.

Visual input prices use the documented $1.00/M rate (4/3 of text input). The
image-generation and video-output configuration fields are not repurposed to
invent output fees.
Channel input-price markups and group multipliers remain effective; a positive
image-input prompt-ratio override applies to the shared image/video input rate.
No GPT cache discount is inferred for Gemini Live. Google publishes a cache price for one
Live model: `gemini-live-1` charges 5% of the input price for cached text ($0.0375), audio
($0.15), images and video ($0.05), without asking for a cache. The tariff states the price
of text as `cached_input_ratio`, and the same discount applies to the other modalities.

`gemini-4-live-translate` costs $3.50 for input and $21.00 for output, and
`gemini-transcribe-live-1` $2.50 for input and $15.00 for the text that it returns.

### Transcripts, history and thinking

**Both input-audio and output-audio transcription generate billable output
text.** This is in addition to audio usage. The transcript event itself is not a
second receipt. Do not count its characters, feed it to a local tokenizer, charge
it at an independent Whisper model price, or add an audio surcharge after receipt
pricing. Only Google's modality counters determine the token quantities.

**Prior context is billed again on subsequent turns.** Sum authoritative turns;
do not use the last prompt count as the entire session charge, or subtract the
previous turn's prompt count. Context-window compression can reduce the next
turn's context; that is not a negative charge or a refund of a previous turn.

**The normalizer never charges less than a receipt can mean.** Two properties of real
receipts, verified on the Developer API on 2026-09-18 and on Vertex AI on 2026-12-22,
make that necessary:

- `promptTokensDetails` reports less than `promptTokenCount`. One captured turn
  reported 548 prompt tokens against TEXT 306 + AUDIO 222, and the remainder grew
  by a fixed amount per turn. Google documents the field as "modalities that were
  processed", never as an exhaustive partition.
- `thoughtsTokenCount` can sit outside `totalTokenCount` (100 thinking tokens
  against an AUDIO-only response of 61). Google's Live reference defines the total as
  prompt + response candidates, its REST reference as prompt + thoughts + response
  candidates. Developer API sessions produce both shapes; Vertex includes thinking.

The rules are therefore:

- Thinking (`thoughtsTokenCount`, at the text-output rate) and tool-use input
  (`toolUsePromptTokenCount`, at its own modality) are charged besides the prompt and
  response, whether or not the total contains them, and only once when it does. Every
  captured receipt reports thinking outside the response count.
- Tokens without a reported modality stay in explicit `unallocated_tokens` /
  `output_unallocated_tokens` buckets and cost the **dearest** modality of that
  direction. A modality this build does not price, such as a future `DOCUMENT` or
  `MODALITY_UNSPECIFIED` bucket, lands in the same remainder.
- A part of the total that no counter explains is charged as unattributed output.
- Cached tokens (`cachedContentTokenCount`) are part of the prompt. They cost the model's
  cache price, which `gemini-live-1` has, and otherwise the full price; that charge is
  labeled an upper bound.
- Negative or fractional counts, a modality count larger than its parent, a total below
  `prompt + response`, and a receipt that states two different response counts are
  rejected. Protobuf omission of a zero scalar is accepted as zero.

Vertex AI names the response counters `candidatesTokenCount` and
`candidatesTokensDetails`; the Developer API names them `responseTokenCount` and
`responseTokensDetails`. Both names are read.

Using the bundled Developer rates, 100K text, 200K audio, 300K image and 400K
video input tokens, plus 200K text and 300K audio output tokens, cost **$5.875**.
100K thinking tokens reported next to them add $0.45.
Group ratio 2 yields $11.75; group ratio 0 remains free. Session rounding occurs once,
not once per streamed chunk. Vertex bills the same prices from its own catalog.

### Receipt lifecycle and uncertainty

The collector accepts **only upstream** `usageMetadata`. Client-shaped usage is
rejected before forwarding. Audio chunks, transcript deltas, cancellations and
function arguments/results are passed through but are never usage receipts.

The implemented receipt contract coalesces monotonic refinements within an
unfinished server turn and commits its final snapshot at completion. Duplicate
suppression is turn-local: two different turns can legitimately have identical
counts. Extended Thinking's `IN_PROGRESS` spoken segments remain pending until
`IDLE`. Aggregate input and output must not decrease within that unfinished
scope. Unallocated counts may move into known modalities without falsely marking
the refinement as a regression. A genuine regression retains the earlier,
larger accepted snapshot and marks the evidence incomplete.

**Public documentation does not provide a unique receipt ID or a complete
ordering guarantee for every usage/transcription/background-thinking frame.**
The tests exercise this explicit normalization contract; they are not captured
proof of every production backend sequence. In particular, a fully replayed
terminal frame with no identity cannot be distinguished from a new equal-cost
terminal turn. There is no hidden reconnect and no paid-input replay. A schema or
sequence that fails validation closes the metered session and is flagged for
reconciliation instead of continuing unpriced work indefinitely.

The gateway pings the provider every 10 seconds. When Google gives no sign of life for 25
seconds, the session is settled and the caller gets close code `1013`
(`gemini_live_upstream_lost`). On another host, which may not answer pings, the limit is
5 minutes until its first pong. When the gateway shuts down, it closes the caller's socket
with code `1001` (`gemini_live_gateway_shutdown`) and accepts no further input; the
provider is then read for at most two seconds and the session is settled before the
process exits.

Both readers join before settlement. After downstream loss, the upstream reader
has a bounded two-second drain for final usage. Already measured partial work is
retained. Known idle/zero sessions refund the reservation. Unresolved work keeps
`max(observed charge, estimate floor)` as an explicitly labeled **estimate**, not
an invented exact bill. The floor is at least the admission reservation and the
priced work the provider demonstrably received, but never more than the prepaid
reservation; unused funding for turns that never started is refunded.

A turn that was requested but never seen may still have run. When the connection ends
without a close frame of the provider, or the caller leaves, the floor therefore also
contains one further turn: the conversation it reads again plus the output allowance, at
the rates that were reserved for it. This applies after a `turnComplete`, realtime text,
an `activityEnd` or `audioStreamEnd` after speech, speech whose end the provider detects
itself, and a function result that is not `SILENT`. It does not apply when the provider
closed the session with a close frame. When the caller leaves, a pong of the provider
proves that it read all input, which rules out a continued turn and more than the first
moment of a detected one, but not a requested one.

Microphone audio that no turn answered is the ordinary end of a voice session. Google does
not count silence: twenty seconds of it before a sentence added nothing to the receipt of a
Vertex session. Such a session costs its receipts plus the bound of one turn that could have
begun unseen: the conversation it reads again, the audio since the last receipt and 128
output tokens (with an avatar also one second of video). The admission reservation is then no
floor, and the log says `billing_estimate_reason: trailing_microphone_audio`, with the
receipts alone in `realtime_observed_quota`. A charge labeled `trailing_microphone_audio` has
no cap for long sessions, because it covers at most one further turn and an amount that cannot
be confirmed is charged in full. Models that reason in the background keep the
whole output allowance in that bound. The rule needs at least one receipt and a provider that
closed the session or proved to have read all input. It does not apply after a sign of an open
turn, which is detected speech (`voiceActivity`), its transcription, an interruption or an
empty `serverContent`, nor when text, a picture, a function result, an `audioStreamEnd` or an
earlier turn without a receipt is open: those keep the floor described above, to which
detected speech without an answer adds the same bound.

A session of a model that only transcribes has no turns. Google sends no `turnComplete`:
every final `inputTranscription` carries a receipt of the audio since the previous one,
silence included, at 25 tokens per second. All receipts are charged. The audio that none of
them counts is charged at the audio price, plus 128 output tokens at most when the provider
heard no speech in it, and otherwise one output token for each audio token, which is more
than speech can contain. This charge has the same label, `trailing_microphone_audio`.

Other concurrent input after the start of a final response can
remain unresolved without a later receipt; clients should end input and wait
for the final usage/turn boundary before closing. Inspect
`realtime_billing_complete`, billing issues and estimated-charge metadata.

`realtime_billing_complete` describes **receipt/lifecycle completeness**, not
exact modality pricing. Input or output tokens without a modality, and cached OpenAI
tokens without one, set `realtime_pricing_upper_bound=true`: the row charges the most
that the receipt can mean, so a row may be billing-complete **and** a pricing upper
bound. `realtime_pricing_lower_bound=true` is set only when a reported modality has no
price at all; settlement then keeps the funded estimate if that is higher. Missing receipt
evidence is a separate condition and follows the estimate policy above.
Do not present either kind of row as an exact provider invoice.

A rejected receipt at a committed boundary permanently marks that turn as
incomplete, even when a later turn has valid usage. Its earlier measured snapshot
is retained, not silently presented as the complete final amount. The original
decode error also reaches the socket pump so metering can stop the session.
A corrected snapshot within the same still-unfinished turn can repair that
collector state; a different turn cannot. Neither path adds transcript charges.

Gemini reservations use a 120-second allowance at 25 audio tokens/second in both
directions (as text when the tariff has no audio price), priced by the actual
resolver. This is not a minimum session fee.
Unlike the historical trusted-user optimization, Live retains this reservation
so missing evidence does not become a fabricated free session. Invalid or
unpriceable reservation configurations are rejected before provider work.

### Prepaid session budget

The admission reservation is the first slice of a per-session budget that every
forwarding decision consults. Before a client operation reaches Google, the
gateway bounds its tokens from the wire (text at one token per UTF-8 byte, PCM
audio at 32 tokens per second of its declared sample rate, images per 768-pixel
tile with a 2,240-token floor) and requires the reservation to cover all
receipted spend, the in-flight turn and the next turn. Each turn is assumed to
re-bill the whole context at the most expensive **priced** input rate, plus a
per-turn output allowance (`generationConfig.maxOutputTokens` when set,
otherwise 3,000 tokens) at the most expensive priced output rate, plus the
[tools that Google runs](#tools-that-google-runs). Context only
ever holds modalities the budget funded, so a modality without a price never
lowers that bound. The setup's response modality and any media in its system
instruction must have a price before the setup is forwarded; each later
operation is priced in its own modality when it arrives, so a session that adds
an image, audio or video mid-conversation extends its reservation (atomically,
for the user and the finite token) before that frame is forwarded. A tariff
without audio prices reserves its admission allowance as text. Streamed output and per-turn receipts
update the same budget. When it falls short, the user and finite-token balances
are debited atomically for the increment; if that fails, the operation is not
forwarded, the session closes with `gemini_live_quota_exhausted`, and any
unfunded provider generation is stopped. File references, compressed audio,
other media that cannot be bounded locally, and work in a modality the tariff
cannot price close with `gemini_live_unpriceable_input`. Free groups are never reserved or refused.
Hidden thinking beyond the allowance in one turn is the only work a receipt can
report above the reservation; it is charged as measured, and no further turn is
funded.

## Explicit boundaries

- Catalog membership is not a Live admission gate. A syntactically valid model
  configured by an administrator reaches the selected native backend once local
  authentication, channel permissions, and pricing requirements are satisfied.
  This does not claim implementation of every future native feature or receipt
  schema; unsupported metering cannot silently become unbilled work.
- Known Live-only models remain incompatible with Google REST generation.
  For an unpinned REST request, the relay skips incompatible channels and may
  use a compatible third-party bridge. Local mismatches neither consume nor
  expand the provider retry budget. A terminal provider failure stops replay;
  a later local mismatch cannot hide that real failure behind a transport error.
  HTTP **400** with `unsupported_model_transport` is returned when no compatible
  provider was attempted, or the caller explicitly pinned an incompatible
  channel. Remediation URLs retain and escape the caller's model alias. Internal
  one-api errors were already excluded from channel-health penalties.
- Pricing defaults, static model suggestions, and operator-configured catalogs
  are distinct surfaces. A price entry is not a promise of every transport.
  Vertex Live suggestions no longer disappear because of implementation or
  assumed entitlement restrictions. Existing operator configuration is not
  silently rewritten. Vertex Live models bill at Vertex's own published Live
  tariffs, never at prices imported from the Developer API.
- Client-executed `functionDeclarations` and matching `toolResponse` messages are
  supported, including non-blocking calls. For Extended Thinking, and for
  `gemini-live-1` and `gemini-4-live` with a thinking level above `MINIMAL`, omitted
  function `behavior` defaults to `NON_BLOCKING`; explicit `BLOCKING` is rejected
  during setup. Responses are bound to outstanding call IDs within the connection.
  Unsolicited, duplicate or cancelled responses are rejected, also after the last part
  of a result that was sent with `willContinue`.
- Ephemeral tokens of the Developer API are not supported: `POST /v1beta/auth_tokens` and
  `POST /v1alpha/auth_tokens` answer **400** and name the metered endpoint. Such a token
  connects a browser directly to Google, which reports neither the connection nor its usage
  to the server that issued the token. Browsers can use the metered WebSocket instead, see
  [Browser handshakes](#browser-handshakes-and-operator-trust).
- The Live Interactions API is another protocol, billed by session time, and is not served.
  `gemini-live-duplex-1` exists only there, so `/v1/realtime` and every REST route refuse it
  and say why. `gemini-live-1` is served over the Live API.

Each socket has a 4 MiB message limit, bounded setup and write deadlines, a
24-hour ceiling, a bounded provider silence, bounded pending function IDs and the shared receipt
capacity. JSON duplicate keys and excessive nesting are rejected. Server
logs/audits contain counters and bounded diagnostics, not audio, transcripts,
keys or tool payloads. Upstream error text is not used as a close-frame diagnostic.
The separately invoked CLI probe can print its bounded transcript preview.

## Validation and source record

The test suite covers real bidirectional local WebSockets; model pinning and
credential isolation; text/audio/transcript/function/cancellation frames; binary
JSON; late usage after disconnect; forged client receipts and repeated setup;
price vectors through the production resolver; history/compression/duplicates;
zero omissions and invalid counters; thinking/tool conservation; partial/idle
settlement; group/override/rounding behavior; and bounded ledger/tool state.

The modality-pricing regressions (PR #638 review) drive the production
`RelayRealtime` handler, a loopback Developer or Vertex provider and the SQLite
ledger: `TestGeminiLiveTariffMatrix` (complete, partial, inherited, bounded,
omitted/zero-base, invalid and unpriced tariffs from raw persisted JSON),
`TestGeminiLiveModalityTransitionsFundBeforeDispatch` (text, audio, image,
video and a mixed turn in one session, with a top-up observed before the large
frame reaches the provider), `TestGeminiLiveNewModalityRefusedBeforeDispatch`,
`TestGeminiLiveIncompleteTariffSettlement` and
`TestGeminiLiveBoundedImageConcurrentSessionsCannotOversubscribe`. Expected
charges are computed from hand-written rates, not from the resolver.

These automated tests use existing Go/CI dependencies and local fixtures. The
captured production receipts above are retained evidence, not fresh provider
calls made by this review. **No paid Google request or account-specific
availability check was made during the follow-ups.** Before relying on exact
production invoices, reconcile a consented small real session against Google's
raw modality receipts and billing export, especially Extended Thinking and
proactive silence. Do not replace that evidence with a mocked-test claim.

Additional review regressions cover malformed final usage plus a later valid
turn (ordinary, separate-boundary and background-IDLE cases), reservation-floor
preservation through the production billing resolver, same-turn correction,
actual WebSocket subprotocol responses, ephemeral-token error remediation and
the administrator-only channel-update boundary. Test-only revision
`edccca4e1529a5134c8ea8455291744d31572b0e` precedes the corresponding production
fixes. CI run **35377875469** records red evidence; acceptance is in PR #409.

The `fix/live` follow-up adds test-only revision
`2bbb865e6bd24e89cb1f78355b1bbd19f1349ae0`. CI run **35414178370**, artifact
**10575027928**, records nine top-level assertion failures before implementation:
additional-total ambiguity, inclusive tool refinement, four retry scenarios in
both cache/database modes, malformed probe receipts, the drifting thinking
oracle, and IDLE-only completion. The output-regression control passed unchanged.
Accounting, routing and probe fixes are separate commits; acceptance and limits
are recorded in PR #412. No CI workflow was added or weakened.

Vertex test-only revision `a231cfb13b16a325e8daac7c17157f57764620ea` and CI
**35418999823**, packages artifact **10577595398**, reproduce four independent
failures: catalog visibility, endpoint metadata, native eligibility, and the
WebSocket conversation. Regression tests also cover the actual dashboard
catalog handler, OAuth-header isolation using synthetic cached tokens,
project/location/model binding, configured IDs outside the catalog, upstream
HTTP denials, and independent channel-price reservation/settlement vectors.
These fixtures do not claim a live Google OAuth exchange or actual project
entitlement. Final revision and full CI acceptance are recorded in PR #413.

Official source record:

- [Developer pricing](https://ai.google.dev/gemini-api/docs/pricing)
- [Live API reference](https://ai.google.dev/api/live)
- [Live best practices: billing, context, transcription](https://ai.google.dev/gemini-api/docs/live-api/best-practices)
- [Live thinking and interaction status](https://ai.google.dev/gemini-api/docs/live-api/thinking)
- Read 2026-12-22: [Live tools](https://ai.google.dev/gemini-api/docs/live-api/tools),
  [session limits and resumption](https://ai.google.dev/gemini-api/docs/live-api/session-management),
  [tool prices](https://ai.google.dev/gemini-api/docs/pricing#pricing-for-tools),
  [counting billed searches](https://ai.google.dev/gemini-api/docs/google-search#counting-billed-search-queries),
  [Vertex prices](https://cloud.google.com/vertex-ai/generative-ai/pricing) and
  [Vertex Live reference](https://docs.cloud.google.com/gemini-enterprise-agent-platform/reference/models/live-api)
- [Gemini 3.8 Live](https://ai.google.dev/gemini-api/docs/models/gemini-3.8-live)
- [Extended Thinking](https://ai.google.dev/gemini-api/docs/models/gemini-3.8-live-extended-thinking)
- Read 2026-12-22: [Developer API prices](https://aistudio.google.com/docs/pricing),
  [Live transcription](https://aistudio.google.com/docs/live-api/live-transcribe) and
  [Live Interactions](https://aistudio.google.com/docs/live-api/duplex)
- [Vertex Live session endpoint, OAuth and model resource](https://docs.cloud.google.com/vertex-ai/generative-ai/docs/live-api/start-manage-session)
- [Vertex Live overview](https://docs.cloud.google.com/vertex-ai/generative-ai/docs/live-api)
- [Google Go SDK Live transport and authentication](https://github.com/googleapis/go-genai/blob/main/live.go)
- [Google ADK native Live event handling](https://github.com/google/adk-python/blob/main/src/google/adk/models/gemini_llm_connection.py)
- [Browser WebSocket handshake rules](https://websockets.spec.whatwg.org/)
