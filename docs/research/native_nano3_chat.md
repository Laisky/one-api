# Native Gemini Nano Banana 3

The gateway exposes `gemini-nano-banana-3` on the native Developer API
(v1beta) and Vertex (global GenerateContent) Chat routes. The integration
explicitly requests 1K square output. The standard tariff is $1.50/M input,
$7.50/M text/thinking output, and $0.0336 per 1K image (1120 image tokens
at $30/M). Vertex cached input costs $0.15/M; Developer caching is unavailable.
Operator tariffs remain authoritative. The image admission reserves the entire
maximum-image bound (59 images) because a small text limit cannot safely
bound rendered images; settlement uses observed images and refunds the
unused hold. A measured inconsistent image receipt is conservatively priced
upward. Existing Nano Banana 2.1 pricing and wire remain unchanged.

The current qualified subset supports only text/reference-image inputs,
text/1K square image outputs, and native level-based reasoning. It explicitly
rejects unsupported generation controls instead of discarding them. The
gateway does not advertise this model in the Gemini OpenAI-compatible catalog.
Custom resolutions (including 2K, 4K and 8K), non-square output, upscaling,
layering/SVG tasks and nonstandard processing tiers require separate native
request controls, output validation and receipt accounting. Video, file inputs,
grounding, and the Interactions API are outside this route. Upstream credential
entitlement is not a registry condition.

Official references:
- https://aistudio.google.com/docs/models/gemini-nano-banana-3
- https://aistudio.google.com/docs/pricing#gemini-nano-banana-3
- https://docs.cloud.google.com/gemini/platform/models/gemini/nano-banana-3
- https://cloud.google.com/model-garden/pricing
