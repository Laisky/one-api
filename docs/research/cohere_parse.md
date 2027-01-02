# Cohere document Parse support

The native Cohere API has distinct document models, not chat models:
- [Release notes](https://docs.cohere.com/v2/changelog): exact IDs parse-v5.0 and parse-v5.1, with 5.1 a drop-in upgrade. USD 1.50 and USD 1.00 per 1,000 pages respectively; 5.0 deprecation is February 15, 2027.
- [Parse reference](https://docs.cohere.com/v2/reference/parse): POST /v2/parse, document.type image_url, input URI or HTTP(S) image, default Markdown or explicit blocks, one authoritative page receipt in meta.billed_units.pages. PDF/file URLs are unsupported. File size 20 MB, 50 megapixels or 200 MB decoded, whichever first.
- [Parse model documentation](https://docs.cohere.com/docs/parse): 5.1 context 8192.

Gateway clients continue using POST /api/paas/v4/layout_parsing with model and file, optionally output_format (markdown or blocks). The Cohere adaptor maps to /v2/parse. Native results are delivered unchanged, with image annotations, bounding boxes, table contents and finish reason intact. Other OCR providers retain their existing DTO and endpoints; output_format is Cohere-only. Chat, rerank and embedding requests cannot invoke this new Parse route.

The gateway intentionally qualifies PNG/JPEG only, with a lower existing operator image limit if configured. For remote images it uses the existing guarded public-only HTTP client and validates bytes/dimensions before sending a data URI to the provider; arbitrary URLs, credentials, PDF, and unsupported page/range/Zhipu-specific controls do not cross the provider boundary. No actual external fetch or inference is required for tests. Other image formats are not advertised as qualified.

The page tariff is distinct from token billing. Admission reserves one page prior to native dispatch. Operator per-page price overrides remain authoritative; missing page tariff is rejected rather than treating tokens as free. A positive typed provider page count is authoritative even if it exceeds one, with overage flagged. Missing, invalid, contradictory or unreadable evidence retains one-page allowance as an estimate. Delivery failures settle accepted work exactly once without retry. No token counts are fabricated.

Acceptance uses actual RelayOCRHelper, local mock native /v2/parse, synthetic user/token quota, exact durable hold, settled request/log quota, receipt and native body. Guarded remote image conversion uses a mock transport only. Provider entitlement and network access remain operator/user concerns; no credentials or live paid calls were used.
