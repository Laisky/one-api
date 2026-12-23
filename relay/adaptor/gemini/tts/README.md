# Gemini speech compatibility

This implementation extends PR #438 beyond the initial catalog-only audit. The
transport limitations recorded in `../../GEMINI_PROVIDER_AUDIT_20260930.md` describe
the initial catalog commit, not this speech implementation.

## Endpoint and models

`POST /v1/audio/speech` accepts the standard speech request shape for these models:

| Model | Gemini API | Vertex AI |
| --- | --- | --- |
| `gemini-3.8-flash-tts`, `gemini-3.8-flash-lite-tts` | Yes | Yes |
| `gemini-3.1-flash-tts-preview` | Until January 30, 2027 | Until February 28, 2027 |
| `gemini-2.5-flash-preview-tts`, `gemini-2.5-pro-preview-tts` | Until January 30, 2027 | Use the names below |
| `gemini-2.5-flash-tts`, `gemini-2.5-pro-tts` | No | Until June 15, 2027 |
| `gemini-2.5-flash-lite-preview-tts` (one speaker) | No | Until January 28, 2027 |

Authentication, channel selection, model aliases, quota admission, and billing use
the existing gateway. Google Gemini and Gemini OpenAI-compatible channels both use
Google's native GenerateContent speech protocol, not Google's OpenAI-compatible chat
endpoint. Vertex AI uses native project routing and ADC. Its prices are Google
Cloud's own **gross** prices: Google returns half of the price of the 3.8 models as
credits until December 31, 2026, and the gateway does not deduct credits. Set channel
prices to change that.

Vertex AI answers 400 to every `maxOutputTokens` of a speech model, so the gateway
sends none and refuses `gemini.max_output_tokens` on a Vertex channel.

```sh
curl "$ONE_API_BASE_URL/v1/audio/speech" \
  -H "Authorization: Bearer $ONE_API_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "model": "gemini-3.8-flash-lite-tts",
    "input": "Hello! These words are spoken exactly as written.",
    "voice": "Kore",
    "instructions": "Warm and relaxed",
    "response_format": "wav",
    "extra_body": {"gemini": {"max_output_tokens": 1024}}
  }' --output speech.wav
```

`input` remains a verbatim transcript. `instructions` becomes
`parts[].speech_metadata.style`, never a prefix spoken aloud. Use Gemini voice
names or a project-authorized voice ID/key; OpenAI voice names are not silently
mapped. Single-speaker custom voice strings are forwarded without logging their
values. Creating/listing/cloning voices and consent management are not implemented
by this endpoint. OpenAI custom-voice **objects** are not accepted.
`gemini.language_code` (for example `de-DE`) sets the language of the voice.

The models before 3.8 have no field for the style and no custom voices. For them,
`instructions` precede the transcript in the text (`Say cheerfully: Hello!`), as
Google documents, and `voice` must be a prebuilt one.

## Formats and streaming

Supported output formats are `mp3` (default), `opus` (Ogg), `aac` (ADTS), `flac`,
`wav`, and `pcm`. PCM is headerless signed 16-bit **little-endian**, mono, 24 kHz.
WAV parsing walks RIFF chunks and emits one exact-length header; it does not assume
that every upstream WAV has a 44-byte header. The native request explicitly asks
for `AUDIO_L16` at 24 kHz. Valid upstream WAV is also understood.

WAV/PCM at speed 1 work without ffmpeg. Other codecs and speed changes (0.25-4)
require ffmpeg on `PATH`, checked before reservation. Conversion uses a bounded,
context-cancellable process with fixed arguments and no shell, filenames, URLs,
transcripts, or caller-defined filters. It does not alter billable upstream tokens.

`stream: true` selects native `streamGenerateContent?alt=sse` and binary output.
`stream_format: "sse"` selects native streaming and standard-style
`speech.audio.delta` / `speech.audio.done` events with base64 audio. For low-latency
incremental delivery, choose **PCM at speed 1**. Other formats/speed changes buffer
the bounded native audio before conversion, then return chunks. They are not
advertised as low-latency transcoding. SSE error paths emit `error`, not a false
success event or the chat `[DONE]` sentinel. This is not the WebSocket Realtime or
Gemini Live protocol. The 2.5 models do not stream on the Gemini API; a streaming
client gets their finished audio in chunks.

```json
{
  "model": "gemini-3.8-flash-tts",
  "input": "Hello there!",
  "voice": "Kore",
  "response_format": "pcm",
  "stream_format": "sse",
  "gemini": {"max_output_tokens": 512}
}
```

A valid `MAX_TOKENS` response is a **terminal truncated success**: buffered audio
is encoded and returned instead of discarded, and trailing usage is still read.
`speech.audio.done` includes `truncated: true`; unary and buffered responses also
include `X-Gemini-Finish-Reason: MAX_TOKENS`. An already-started binary PCM stream
cannot retroactively gain that header. Refusals, invalid audio, exceeded byte/token
budgets, and invalid or regressing usage remain errors.

## Optional two-speaker extension

The gateway accepts `gemini` at the top level or inside the existing `extra_body`
normalization. Unknown fields are rejected rather than silently discarded.
Exactly two prebuilt voices and 2-128 turns are supported; turn text concatenation
must equal `input` exactly. Omit the top-level `voice` in this mode. The models
before 3.8 read the dialogue from the text, take one style for all of it
(`instructions`) and refuse a `style` of a turn.

```json
{
  "model": "gemini-3.8-flash-tts",
  "input": "Hello Jane!Hi Joe!",
  "response_format": "wav",
  "gemini": {
    "speakers": [
      {"speaker": "Joe", "voice": "Puck"},
      {"speaker": "Jane", "voice": "Kore"}
    ],
    "turns": [
      {"speaker": "Joe", "text": "Hello Jane!", "style": "cheerful"},
      {"speaker": "Jane", "text": "Hi Joe!", "style": "relaxed"}
    ],
    "max_output_tokens": 1024
  }
}
```

## Billing and failure behavior

Speech is billed by text input, cached input, and audio output **tokens**, not
input characters. The pricing snapshot is frozen at request start and uses the
existing channel/provider/global resolution and time windows. Explicit audio
multipliers and legacy scalar/completion overrides remain effective. Buckets are
summed with decimal arithmetic and rounded once. The temporary reservation covers
8,192 input tokens and the requested output budget (default 16,384); unused quota
is released at settlement. Every request reserves, whatever the balance of the
user. Every answer that Google bills is charged. Audio overrides are resolved from the full effective
configuration, including time windows; an empty audio block is not an override.

Cumulative upstream usage snapshots replace earlier snapshots instead of being
added per audio chunk. Missing, negative, regressing, or oversized counters cannot
be treated as authoritative complete usage. An accepted answer marks the
existing accepted-work flag **before** writing downstream, preventing automatic
replay and erroneous refunds after client disconnect. The usage of an answer is
read before its audio is validated, so an answer without audio is charged like any
other. Settlement runs on the existing
lifecycle-tracked detached billing path, with request/user/token ledgers reconciled.

What a failed request costs follows
https://ai.google.dev/gemini-api/docs/billing#am-i-charged-for-failed-requests and,
for Vertex AI, https://cloud.google.com/vertex-ai/generative-ai/pricing:

| Outcome | Charge |
| --- | --- |
| Never sent, or answered with a 4xx or 5xx status | None |
| Prompt blocked, or an abnormal stop other than `SAFETY` before any content | None on the Gemini API; input on Vertex AI |
| Stopped for `SAFETY` | Input, plus output delivered in earlier chunks |
| Text or nothing instead of audio, malformed audio | The reported usage |
| Stream canceled before its first chunk | None on the Gemini API |
| Sent, but the answer was lost | An estimate from the length of the text |
| Gateway encoder failed, or the client left | The reported usage |

A gateway encoder failure is charged because the provider bills the speech; the
consume log marks it with `encoding_failed=true`.

When a stream ends before complete final usage, the receipt is explicitly marked
`usage_complete=false`; missing output is estimated from received PCM at 25 audio
tokens/second, keeping any higher validated cumulative output count. A missing
input count is estimated from the text. Such a charge is an **estimate**, not a
claim of an exact upstream invoice. The consume log and warning identify the
incomplete receipt. Original-model labels and actual-model prices remain distinct.

## Bounds and compatibility

The standard endpoint accepts up to 4,096 input characters, up to 4,096 combined
style characters, and a normalized body up to 128 KiB. Native responses are capped
at 64 MiB wire / 32 MiB PCM and by the requested output token budget. The provider
continues to enforce the actual 8,192-token input limit; a character limit is not a
claim to reproduce Google's tokenizer. No new service or SDK dependency is added.

Chat/Responses/Messages tool conversion, embedding routes,
Gemini Live, and non-Google speech paths are unchanged. Administrators with an
explicit channel endpoint allowlist must enable `audio_speech`; adding a default
does not override that policy. Paid provider calls and project entitlement checks
are intentionally absent from the regression suite.

## Validation

```sh
go test -race ./relay/adaptor/gemini/tts ./relay/adaptor/geminiOpenaiCompatible ./relay/channeltype
go test -race ./relay/controller -run 'TestGeminiSpeech|TestVertexSpeech'
go vet ./...
go test -race ./...
```

The controller suite uses the repository's existing SQLite billing fixture and a
local TLS upstream. Codec tests invoke actual ffmpeg and skip explicitly when it
is not installed. Unit tests cover payloads, cumulative SSE, late usage, terminal
errors, malformed base64/WAV, output bounds, encoder cancellation, and short writes.
No added test is represented as passing until its execution result is available.

## Official protocol sources (reviewed 2026-09-30 and 2026-12-22)

- https://ai.google.dev/gemini-api/docs/generate-content/speech-generation
- https://ai.google.dev/gemini-api/docs/models/gemini-3.8-flash-tts
- https://ai.google.dev/gemini-api/docs/models/gemini-3.8-flash-lite-tts
- https://ai.google.dev/gemini-api/docs/pricing
- https://cloud.google.com/gemini-enterprise-agent-platform/generative-ai/pricing
- https://docs.cloud.google.com/text-to-speech/docs/gemini-tts
- https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/text-to-speech/overview
- https://cloud.google.com/text-to-speech/pricing
- https://developers.openai.com/api/reference/resources/audio/subresources/speech/methods/create

The repository's Gemini adaptor already uses GenerateContent, so this extension
uses the documented GenerateContent speech surface rather than introducing the
separate Interactions API.
