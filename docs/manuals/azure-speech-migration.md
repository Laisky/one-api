# Migrate Azure OpenAI text-to-speech to Azure Speech

Microsoft retires Azure OpenAI `tts` and `tts-hd` v001, and
`gpt-4o-mini-tts` (2025-03-20), on January 20, 2027. The
2025-12-15 `gpt-4o-mini-tts` version retires June 15, 2027.
Check the actual Azure deployment version, not just the One API alias.
See the [Microsoft retirement schedule][retirement].

One API's **Azure Speech** channel is opt-in and accepts the existing
`POST /v1/audio/speech` request and API key from clients. It does not call
Azure OpenAI or change other Azure features, native OpenAI, or transcription.

## 1. Verify compatibility before moving traffic

- Inventory active One API aliases and their Azure deployment versions. Do not
  copy speech input, credentials or customer logs into the rollout record.
- Confirm that the Speech resource region offers the required [OpenAI voices][voices].
  The six short client voice names `alloy`, `echo`, `fable`, `onyx`, `nova`,
  and `shimmer` are mapped to the corresponding standard/HD Speech voices.
  Microsoft’s [voice availability table][regions] lists these exact OpenAI Speech voices as Preview
  in North Central US and Sweden Central. Do not move audio traffic across
  regions without checking the deployment's data residency requirements.
  A generally available Azure-native voice is a separate, explicit voice
  change and needs its own compatibility checks.
- Supported output formats: `mp3` (default), `opus` (Ogg), `wav` (RIFF),
  and `pcm` (raw 24 kHz 16-bit mono). These are returned as binary, not SSE.
  AAC/FLAC, custom voices, non-default speed, and prose `instructions`
  are rejected without an upstream request. Microsoft does not publish
  those legacy voice controls on this REST surface. Do not redirect
  deployments using those features to it. Evaluate changes to callers
  and a separate MAI-Voice assessment before the actual retirement date.
- Synthesize short non-sensitive samples for every in-use voice and format.
  Check decoded audio, error handling, quota charges, and measured latency.
  Record baseline/candidate p50/p95 time to first audio and cost per
  representative character batch when switching real workloads.

## 2. Configure a canary channel

Use a new **Azure Speech** channel (type 62), a Speech resource key, and
the [regional or resource HTTPS synthesis endpoint][rest]. An origin such
as `https://swedencentral.tts.speech.microsoft.com` is accepted; the relay appends
the documented path. A resource origin ending in
`.cognitiveservices.azure.com` uses `/tts/cognitiveservices/v1`.
Do not reuse an Azure OpenAI key or an OpenAI deployments URL.

Add only the model aliases you intend to serve. For example:

```json
{"tts-1":"azure-speech-openai","tts-1-hd":"azure-speech-openai-hd"}
```

Set an explicit, positive **per-character price for each mapped target** in
`model_configs`, using the tariff for that region and voice tier. The numbers
below are an illustrative rate for a local test, not a Microsoft price quote:

```json
{
  "azure-speech-openai": {
    "audio": {"input_unit":"characters","input_price_quantity":1000000,"input_price_usd":10}
  }
}
```

The relay uses the same explicit quote for quota admission and settlement,
including the existing channel group multiplier (zero still means a free group). Microsoft's [character billing][billing]
counts Han characters twice. The gateway sends text as escaped SSML rather
than allowing arbitrary client markup. It never falls back to a token-based
model price. The above rate must not be copied to production.

## 3. Move only qualified aliases

Start in a test group. Verify both the new channel's successful request
and its billable units. Check the existing Azure OpenAI channel still serves
all its unaffected models. When the canary satisfies acceptance, add the new
channel to the intended group and switch only the qualified aliases. Until
retirement, rollback is a channel configuration change: restore the prior
Azure OpenAI alias route, then remove/disable the Speech alias. Never change
both old and new resource keys at the same time. After retirement the old
deployment is not a valid fallback.

If there is no active legacy Azure TTS traffic, no production switch or
new service resource is necessary.

## Optional provider smoke

Use a dedicated non-production Speech key and endpoint injected securely into
the local process environment. Do not paste the key into a shell command or
a shared log. The smoke sends two short synthetic WAV requests and can incur
Speech usage. Run only with explicit permission:

```sh
ONE_API_AZURE_SPEECH_LIVE=1 go test -tags azurespeech_live ./relay/adaptor/azure -run TestAzureSpeechLive -count=1
```

It requires `ONE_API_AZURE_SPEECH_TEST_ENDPOINT` and
`ONE_API_AZURE_SPEECH_TEST_KEY` in the environment. The regular loopback suite
does not require either and makes no network requests to Microsoft.

[retirement]: https://learn.microsoft.com/en-us/azure/foundry/openai/concepts/model-retirement-schedule
[voices]: https://learn.microsoft.com/en-us/azure/ai-services/speech-service/openai-voices
[rest]: https://learn.microsoft.com/en-us/azure/ai-services/speech-service/rest-text-to-speech
[billing]: https://learn.microsoft.com/en-us/azure/ai-services/speech-service/text-to-speech#billable-characters

[regions]: https://learn.microsoft.com/en-us/azure/ai-services/speech-service/language-support?tabs=tts
