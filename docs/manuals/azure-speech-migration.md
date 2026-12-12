# Migrate Azure OpenAI text-to-speech to Azure Speech

Microsoft retires Azure OpenAI `tts` and `tts-hd` v001, and
`gpt-4o-mini-tts` (2025-03-20), on January 20, 2027. The
2025-12-15 `gpt-4o-mini-tts` version retires June 15, 2027.
Check the actual Azure deployment version, not just the One API alias.
See the [Microsoft retirement schedule][retirement].

One API models an **Azure channel as one Azure resource and one key**. A
Foundry AIServices resource serves Azure OpenAI deployments and Azure Speech
with the same key, so one existing Azure channel can serve chat, embeddings,
legacy TTS deployments and Azure Speech together. There is no new channel type
and no database migration.

Azure Speech is opt-in, per channel and per route. It applies only when all of
these hold:

1. the channel is of type **Azure**;
2. its **Azure Speech Endpoint** (`config.azure_speech_endpoint`) is set;
3. the request is `POST /v1/audio/speech`; and
4. the requested model maps to `azure-speech-openai` or
   `azure-speech-openai-hd` in the channel's model mapping.

Every other request on the channel uses the Azure OpenAI deployment path
exactly as before. One API never infers Speech from a hostname, an alias or a
deployment name, and never guesses a Speech hostname. `endpoint_urls` keeps its
existing meaning: an Audio Speech override there still points at an Azure
OpenAI deployment URL, never at Speech.

## 1. Choose your case

- **You do nothing.** Existing Azure channels have no Speech endpoint and
  behave exactly as before, including a deployment that happens to be named
  `azure-speech-openai`. No action is needed until you want to move TTS
  traffic, and none at all if you have no legacy Azure TTS traffic.
- **One AIServices resource for everything.** Keep the existing Azure channel.
  Set its Speech endpoint, add the TTS aliases you want to move, map each to a
  Speech target, and give each target a character tariff (section 3). Chat,
  embeddings and any remaining legacy TTS deployments keep working on the same
  channel and key.
- **A separate Speech resource with its own key.** Create another Azure
  channel for it, with that resource's key and Speech endpoint, and list only
  Speech aliases. The form's Azure OpenAI endpoint is still required; enter
  the resource's endpoint there. A channel whose every model maps to a Speech
  target serves only `/v1/audio/speech`: its chat health check reports "not
  applicable" instead of probing, and a model reset refuses without changes.

## 2. Verify compatibility before moving traffic

- Inventory active One API aliases and their Azure deployment versions. Do not
  copy speech input, credentials or customer logs into the rollout record.
- Confirm that the resource's region offers the required [OpenAI voices][voices].
  The six short client voice names `alloy`, `echo`, `fable`, `onyx`, `nova`
  and `shimmer` map to the corresponding standard and HD Speech voices.
  Microsoft's [voice availability table][regions] lists these OpenAI Speech
  voices as **Preview**, in North Central US and Sweden Central only. If your
  resource is elsewhere, use a separate Speech resource in a supported region,
  and check data residency before moving audio across regions. A generally
  available Azure-native voice is a separate, explicit voice change with its
  own compatibility checks.
- Supported output formats: `mp3` (default), `opus` (Ogg), `wav` (RIFF) and
  `pcm` (raw 24 kHz 16-bit mono), returned as binary, not SSE. AAC, FLAC,
  custom voices, non-default speed and prose `instructions` are refused before
  any upstream request; Microsoft does not publish those controls on this REST
  surface. Callers that use them should stay on their deployment until a
  separate assessment (for example MAI-Voice) is done.
- **Private endpoints and DNS.** The gateway must resolve and reach the Speech
  endpoint you enter. Behind a private endpoint, use the resource's custom
  domain with its full synthesis path, and confirm that the private DNS zone
  resolves it from every gateway replica. Speech requests never follow
  redirects.
- Synthesize short non-sensitive samples for every voice and format in use.
  Check decoded audio, error handling, charges and measured latency. Record
  baseline and candidate p50/p95 time to first audio, and cost per
  representative character batch, before switching real workloads.

## 3. Configure Speech on a channel

**Speech endpoint.** Enter the [synthesis endpoint][rest] over HTTPS, with no
credentials, query or fragment:

| You enter | The relay calls |
| --- | --- |
| `https://<resource>.cognitiveservices.azure.com` | `.../tts/cognitiveservices/v1` |
| `https://<region>.tts.speech.microsoft.com` | `.../cognitiveservices/v1` |
| any other host, with `/cognitiveservices/v1` or `/tts/cognitiveservices/v1` | that URL as entered |

A bare host is completed only for the two Microsoft domains above (in any
letter case); any other host without a synthesis path is refused. An invalid
endpoint fails closed: Speech requests on that channel get a 503 and are never
sent to a deployment. The relay sends the channel key only in the
`Ocp-Apim-Subscription-Key` header for Speech, and in `api-key` for Azure
OpenAI, as before.

**Models and mapping.** Add only the aliases you intend to move, and map each
to a Speech target, for example:

```json
{"voice":"azure-speech-openai","voice-hd":"azure-speech-openai-hd"}
```

Mapping an existing alias such as `tts-1` moves all of its traffic on this
channel to Speech. To move gradually, add a new alias first, or use a second
channel (section 5). A Speech target requested on any other endpoint, such as
transcription or chat, is refused locally without a provider call and moves to
another eligible channel without using a retry.

**Pricing, per model.** Each Speech target needs an explicit, positive
character tariff in `model_configs`, for that region and voice tier. Every
other model on the channel keeps its own token pricing. The numbers below are
an illustrative rate for a local test, not a Microsoft price:

```json
{
  "azure-speech-openai": {
    "audio": {"input_unit":"characters","input_price_quantity":1000000,"input_price_usd":10}
  }
}
```

The editor's save check, the models page, the model reset and the relay all
judge each model by its own route. On a channel with a Speech endpoint, a
Speech target without a tariff, or any Speech target while the endpoint is
invalid, is reported before you save, is not offered to users, and is refused
at request time. On a channel without a Speech endpoint, a mapping to
`azure-speech-openai` is an ordinary deployment mapping and is judged exactly
as before. The relay uses the same quote for quota
admission and settlement, including the group multiplier (zero still means a
free group). Microsoft's [character billing][billing] counts Han characters
twice. Text is sent as escaped SSML, never as client markup. There is no
fallback to token pricing, and the example rate must not reach production.

**Health check.** A channel with chat models is probed with a chat model, as
before. There is no paid TTS probe.

## 4. Qualify the resource before release

Before enabling Speech in production, run one Azure OpenAI request and one
Speech synthesis through the same resource and key. Use a non-production
AIServices resource, with the key injected into the local process environment
rather than pasted into a shell or shared log. The test sends one short chat
completion and one short WAV synthesis, and incurs usage, so run it only with
explicit permission:

```sh
ONE_API_AZURE_UNIFIED_LIVE=1 go test -tags azurespeech_live ./relay/adaptor/azure -run TestAzureUnifiedResourceLive -count=1
```

It reads `ONE_API_AZURE_UNIFIED_TEST_KEY`, `ONE_API_AZURE_UNIFIED_TEST_BASE_URL`,
`ONE_API_AZURE_UNIFIED_TEST_CHAT_DEPLOYMENT`,
`ONE_API_AZURE_UNIFIED_TEST_SPEECH_ENDPOINT` and, optionally,
`ONE_API_AZURE_UNIFIED_TEST_API_VERSION`. For a separately keyed Speech
resource, `TestAzureSpeechLive` (with `ONE_API_AZURE_SPEECH_LIVE=1`,
`ONE_API_AZURE_SPEECH_TEST_KEY` and `ONE_API_AZURE_SPEECH_TEST_ENDPOINT`) sends
one standard and one HD synthesis. The regular test suite needs neither and
makes no requests to Microsoft.

If no qualifying resource is available, treat that as a release blocker for
enabling Speech, not as a pass.

## 5. Roll out, move traffic and roll back

**Rolling deployment.** Upgrade every gateway replica before setting any
Speech endpoint. An older binary ignores `azure_speech_endpoint` and would send
a Speech-mapped alias to an Azure OpenAI deployment named
`azure-speech-openai`, which normally fails.

**Move traffic.** Start in a test group. Verify the successful request and its
billable characters, and check that the channel's other models still work.
When the canary passes, add the alias to the intended group. For a gradual
move of an existing alias, keep the legacy channel and add a second channel
that maps the same alias to Speech; both serve the alias in one group. A
request Speech cannot honour (`instructions`, a non-default speed or AAC) is
refused locally before any provider call and moves on to the legacy channel
without using a retry or charging. A request pinned to one channel never
switches channel.

**Roll back.** First clear the Speech endpoint, or remove the Speech aliases,
on every channel; only then roll the binary back. Until retirement, restoring
the previous mapping sends TTS back to the legacy deployment. Never change old
and new resource keys at the same time. After retirement the old deployment is
not a valid fallback.

## 6. Failure handling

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

[retirement]: https://learn.microsoft.com/en-us/azure/foundry/openai/concepts/model-retirement-schedule
[voices]: https://learn.microsoft.com/en-us/azure/ai-services/speech-service/openai-voices
[rest]: https://learn.microsoft.com/en-us/azure/ai-services/speech-service/rest-text-to-speech
[billing]: https://learn.microsoft.com/en-us/azure/ai-services/speech-service/text-to-speech#billable-characters
[regions]: https://learn.microsoft.com/en-us/azure/ai-services/speech-service/language-support?tabs=tts
