# Log-shaped relay A/B, December 14, 2026

## Workload and behavior gates

The frozen 24-hour window ended at 01:50:45 UTC and included 7,903 stored One API request traces. The unified platform independently showed 7,166 trace-correlated log records and 1,017 POST/200 spans. Stores have different retention and semantics, so these counts are not interchangeable. Only aggregates were used: no customer payloads, prompts, downstream replies, keys or request identifiers were exported.

| Matched successful route | Requests | Body p50 / p95 | Prompt tokens p50 / p95 |
| --- | ---: | ---: | ---: |
| Buffered Chat Completions | 703 | 95 / 3,170 bytes | 31 / 696 |
| Streaming Chat Completions | 87 | 148,821 / 153,294 bytes | 40,227 / 41,402 |
| Streaming Responses | 6 | 1,689 / 12,350 bytes | 312 / 2,590 |

The sample also included Chat and Responses 401s, Responses and Embeddings 403s, and Messages 404s before dispatch. They are not treated as inference throughput. The mixed fixture checks authorization refusal, no dispatch for it, one upstream call per success, exact reply text and usage, routing through the Chat-to-Responses bridge, streaming terminal frames and durable quota settlement. Its fixed success mix is 88% buffered Chat, 11% streaming Chat and 1% streaming Responses. The split within those groups, including 3% same-size mixed-script input, is deliberately selected for coverage; the log source does not establish a language distribution. The separate long-input cell is an ASCII stress case, not a claim that all live prompts are ASCII.

The workload runs through a real One API process over loopback with an isolated SQLite ledger and a local fake provider. It includes production HTTP routing, request parsing, admission, relay, logging and settlement. It does not include real upstream compute, WAN, PostgreSQL, external reverse proxies or a production rollout.

## First pass: share the request body and optimize exact token splitting

A 5-second diagnostic on an independent 280-request long run attributed 6.85 of 9.15 sampled CPU seconds to prompt tokenization; 6.51 seconds were in its regexp prefix lookup. An allocation regression first failed against the baseline (one match-index allocation per call); the new prefix lookup satisfied the same assertion without allocating an index slice. The canonical matcher restricts the existing regexp character classes to ASCII only after checking the whole input. Unicode and invalid UTF-8 keep the original matcher, special/custom/deadline paths retain their established behavior, and token ranks and merge order do not change. The gateway also reuses its already bounded request body and consolidates duplicated format and BPE paths. Net production source change: 39 fewer physical lines across the four affected implementation files, excluding tests and documentation.

Five independently warmed alternating pairs per cell, Go 1.27.5 on Linux/amd64, gateway GOMAXPROCS=2 and a fixed four-logical-CPU affinity set for the experiment. Both app binaries used the same flags and API-only frontend fixture. All 5,200 timed responses across both versions were verified. Each A/B pair had identical durable request and quota totals. Values are medians of the five run-level observations; the change column is the median of paired percentages.

| Metric | Baseline | Candidate | Paired change |
| --- | ---: | ---: | ---: |
| Mixed p95 completion | 71.87 ms | 66.56 ms | **−7.4%**, improved 5/5 |
| Mixed p50 completion | 45.17 ms | 45.17 ms | +0.2% |
| Mixed gateway CPU per success | 8.65 ms | 8.23 ms | −4.7%, improved 5/5 |
| Long-stream p95 first content | 109.50 ms | 93.92 ms | **−14.6%**, improved 5/5 |
| Long-stream p95 completion | 110.28 ms | 94.40 ms | **−14.0%**, improved 5/5 |
| Long-stream gateway CPU per success | 34.08 ms | 29.67 ms | −16.4%, improved 5/5 |
| Long-stream successful requests/s | 52.50 | 57.24 | +12.2%, improved 5/5 |

Short Chat completion p95 was 50.89 to 51.37 ms (+1.6% paired). The mixed-script long cell was approximately flat, not evidence of a Unicode speedup. The Responses p95 was 47.78 to 49.54 ms with just four samples per run; no improvement is claimed. Unpaced max inter-content gap p95 increased by 0.05 ms in the mixed cell and 0.04 ms in the long cell. These sub-millisecond changes are retained in the evidence, not hidden by relative percentages. These are fixture results and not a production SLO or claims about a model provider. Both reported rounds use the default unpaced mock; deliberately paced smoke tests are not part of these numbers.

The adjacent [paired trial CSV](runs.csv) records each paired trial statistic. For latency rows, the sample count is the number of request-level observations across five runs **per version**. In both rounds, mixed completion uses all 2,000 timed requests; mixed first content and maximum inter-content gap each use the 240 streaming requests (48 per run). The all-stream heavy workload uses 600 observations for each latency metric. A measured zero gap counts as an observation; buffered replies do not contribute to either streaming metric. CPU, RSS and RPS rows show the workload size, not independent resource samples. Warm-up and correctness cases are excluded from reported timings. These are the original timings, not new measurements.

## Final candidate: remove unused tokenizer state

The second pass deletes the unused sorted copy of every token dictionary entry and the unused internal last-piece count. Across the six affected production files this leaves **60 fewer physical lines and 16 fewer nonblank, non-comment lines** than main; the test harness is a separate addition. The first-pass measurement above remains separate. Both rounds compared against the same immutable baseline, not against each other.

| Final metric | Baseline | Candidate | Median paired change |
| --- | ---: | ---: | ---: |
| Mixed p95 completion | 71.59 ms | 67.67 ms | **−4.7%**, improved 5/5 |
| Mixed median completion | 45.20 ms | 45.40 ms | +0.6% |
| Mixed sampled peak gateway RSS | 153.51 MiB | 130.32 MiB | **−14.4%**, improved 5/5 |
| Long-stream p95 first content | 109.68 ms | 91.23 ms | **−14.6%**, improved 5/5 |
| Long-stream p95 completion | 110.17 ms | 93.07 ms | **−14.5%**, improved 5/5 |
| Long-stream gateway CPU per success | 33.75 ms | 28.25 ms | −16.2%, improved 5/5 |
| Long-stream successful requests/s | 52.90 | 59.78 | +12.7%, improved 5/5 |

The second round verified another 5,200 timed responses with identical per-pair request and quota totals. The mixed median was about 0.2 ms higher. The long ASCII stress cell improved first content in every pair; mixed-script stress did not show a speedup. Mixed-script p95 completion was 80.22 to 82.10 ms (median paired +7.0%, 12 observations per run). Sparse Responses measurements and sub-millisecond inter-content gap changes are included in the CSV rather than used to claim a universal win. RSS is sampled, not a kernel high-water mark.

The Go race runtime adds one allocation to both standard-library regexp methods on this toolchain. The allocation assertion is therefore non-race only (0 vs 1 on the standard build). The race build still exercises the semantic differential and concurrency tests.

## Reproduce

Prepare the pinned tokenizer cache as described in the [stream harness README](../../README.md). Build the immutable baseline `e679728f2da25f013a03aff0760a8be8c62ed7b0` and candidate into different paths using Go 1.27.5, `-trimpath -buildvcs=false` and the same API-only embed fixture. Do not overlap builds or profilers with timing. With both binaries ready:

```sh
python3 tests/stream-perf/mixed.py --baseline "$BASE" --binary "$CANDIDATE" \
  --token-cache "$TIKTOKEN_CACHE_DIR" --output "$OUT/mixed" --concurrency 4 --requests 400 --repeats 5
python3 tests/stream-perf/mixed.py --baseline "$BASE" --binary "$CANDIDATE" \
  --token-cache "$TIKTOKEN_CACHE_DIR" --output "$OUT/long" --concurrency 4 --requests 120 --repeats 5 --heavy
```

Baseline SHA-256: `f2f9094e30d651a943a62d8f781ac66a7ad248268b368e1d673432d7681fe39f`. First candidate SHA-256: `2bb32a2dd006730d2fc5f428de55aa28fe0a111c25c6f719535f6e1d84b70c2f`.
Final candidate SHA-256: `c4eec516f4c8d9c972469a7220587dcd055a574dc7efe9e6a491df4614f181d9`.
