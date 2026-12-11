# Migrate Azure OpenAI text-to-speech to Azure Speech

Microsoft retires Azure OpenAI `tts` and `tts-hd` v001, and
`gpt-4o-mini-tts` (2025-03-20), on January 20, 2027. The
2025-12-15 `gpt-4o-mini-tts` version retires June 15, 2027.
Check the actual Azure deployment version, not just the One API alias.
See the [Microsoft retirement schedule][retirement].

One API's existing **Azure** channel type can talk to Azure Speech. The
choice is per channel, in the **Azure Service** setting (`config.azure_service`):
leave it empty for Azure OpenAI / Foundry, which is how every existing Azure
channel is stored and behaves, or set it to `speech`. A Speech channel accepts
the existing `POST /v1/audio/speech` request and client API key. It does not
call Azure OpenAI, and it does not change other Azure channels, native OpenAI,
or transcription. Any other value is refused, so a typo never sends Speech
traffic to Azure OpenAI or the reverse.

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

Create a second channel of type **Azure** and set **Azure Service** to
**Azure Speech**. Use a Speech resource key and the
[regional or resource HTTPS synthesis endpoint][rest]. An origin such as
`https://swedencentral.tts.speech.microsoft.com` is accepted; the relay appends
the documented path. A resource origin ending in `.cognitiveservices.azure.com`
(in any letter case) uses `/tts/cognitiveservices/v1`. Do not reuse an Azure
OpenAI key or an OpenAI deployments URL. The relay sends the key only in the
`Ocp-Apim-Subscription-Key` header, never as a bearer token, and does not
follow redirects.

Add only the model aliases you intend to serve, and map each to a Speech
target. For example:

```json
{"tts-1":"azure-speech-openai","tts-1-hd":"azure-speech-openai-hd"}
```

The editor's save check, the relay, and the models page all judge the channel
by its own service. A Speech channel mapped to an Azure OpenAI model, or an
Azure OpenAI channel mapped to a Speech target, is reported before you save
and refused at request time without a provider call. A model reset on a Speech
channel is refused and changes nothing, because the Azure OpenAI defaults do
not apply to it.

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

## 3. Choose in-place or side-by-side

- **TTS-only Azure channel**: you may switch its Azure Service to Azure Speech
  in place, after replacing its endpoint, key and model mapping with the Speech
  values above. Every request it served must be text-to-speech.
- **Mixed workload** (chat, embeddings, transcription or images alongside TTS):
  keep the existing channel on Azure OpenAI / Foundry and add a second Azure
  channel for Azure Speech. Both can serve the same alias in one group. A
  request the Speech channel cannot honour (for example `instructions`, a
  non-default speed, or AAC) is refused locally before any provider call and
  moves on to the Azure OpenAI channel without using a retry or charging.
  Non-speech endpoints never select the Speech channel. A request pinned to
  one channel never switches service.

## 4. Move only qualified aliases

Start in a test group. Verify both the new channel's successful request
and its billable units. Check the existing Azure OpenAI channel still serves
all its unaffected models. When the canary satisfies acceptance, add the new
channel to the intended group and switch only the qualified aliases. Until
retirement, rollback is a channel configuration change: for a side-by-side
setup, disable the Speech channel or remove the alias from it; for an in-place
switch, set Azure Service back to Azure OpenAI / Foundry and restore the prior
endpoint, key and mapping. Never change both old and new resource keys at the
same time. After retirement the old deployment is not a valid fallback.

If there is no active legacy Azure TTS traffic, no production switch or
new service resource is necessary.

## 5. Failure handling

- A definitive Speech rejection (for example 401, 429 or 503) refunds the
  reservation and may fail over to another eligible channel.
- A transport failure before the request reached Azure Speech is retried like
  any other connection error.
- A transport failure after the request was fully sent leaves the outcome
  unknown: Azure may have synthesized and billed it. The relay returns
  `azure_speech_outcome_unknown` (HTTP 502), refunds the client's reservation,
  logs a warning, and does not replay the request on any channel. The operator
  absorbs any provider charge for that request.
- A paid response that is empty, has the wrong audio type, or cannot be
  delivered to the client is charged once and never replayed.

## Optional provider smoke

Use a dedicated non-production Speech key and endpoint injected securely into
the local process environment. Do not paste the key into a shell command or
a shared log. The smoke sends two short synthetic WAV requests with the Alloy
voice, one standard and one HD, and can incur Speech usage. Run only with
explicit permission:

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
