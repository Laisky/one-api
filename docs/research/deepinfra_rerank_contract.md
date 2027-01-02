# DeepInfra paired reranking

The current [Nemotron 3.5 Rerank model card](https://deepinfra.com/nvidia/Nemotron-3.5-Rerank-8B-BF16/api)
and [Nemotron VL model card](https://deepinfra.com/nvidia/llama-nemotron-rerank-vl-1b-v2/api)
document model-native inference. Their public [model schema API](https://api.deepinfra.com/models/nvidia/Nemotron-3.5-Rerank-8B-BF16)
requires equal-length `queries` and `documents` arrays of at most 1024 pairs,
and returns `scores` with required aggregate `input_tokens`. All three published
Qwen3 reranker schemas use the same paired contract.

| Exact ID | Standard USD/M input tokens | Context per pair |
| --- | ---: | ---: |
| Qwen/Qwen3-Reranker-0.6B | 0.01 | 32768 |
| Qwen/Qwen3-Reranker-4B | 0.025 | 32768 |
| Qwen/Qwen3-Reranker-8B | 0.05 | 32768 |
| nvidia/Nemotron-3.5-Rerank-8B-BF16 | 0.05 | 32768 |
| nvidia/llama-nemotron-rerank-vl-1b-v2 | 0.01 | 10240 |

The canonical gateway rerank endpoint maps a shared text query to each
document before submitting to the exact model's native inference URL.
Top-N remains a gateway-side sorted/truncated view of all provider scores.
A durable reservation uses the documented maximum input context for all
pairs, then settles the actual positive provider input-token count when
it is consistent with that bound. This deliberately over-reserves relative
to short requests because using an unrelated local tokenizer to estimate a
different provider's billable tokens cannot prove the actual context budget;
missing or inconsistent receipts retain the conservative reservation rather
than silently undercharge. Existing administrator tariff/group settings
remain untouched. For unknown/private reranker models, the historical
request and receipt behavior is preserved.

The current VL model supports structured images upstream; gateway support is
restricted to plain text pairs until structured image inputs and accounting
are qualified. Unsupported priority, per-document caps, structured inputs,
and expanded requests over the configured size limit are refused before
reservations and provider transmission. No provider calls are necessary
for qualification: local TLS fixture exercises mapped endpoint, plural
wire, score ordering, measured receipt, uncertain receipt, admission and
durable owner/token ledgers.
