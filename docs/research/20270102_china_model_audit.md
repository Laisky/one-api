# China-provider model catalog audit — 2027-01-02

Scope: public pay-as-you-go model IDs on the existing adapters, with provider-specific prices, capabilities, and routing. All prices below are CNY per million tokens (input/cache-read/output), not subscription prices. No credential, paid inference, production changes, or upstream wire qualification is implied.

| Adapter | Exact model ID | Price | Disposition / official source |
|---|---|---|---|
| Moonshot | `kimi-k3.2-flash` | 2/0.04/8 | [Model guide](https://platform.kimi.com/docs/guide/kimi-k3-2-flash-quickstart), [tariff](https://platform.kimi.com/docs/pricing/chat); 1M context, five efforts, 5m/1h writes 2/4 |
| MiniMax | `MiniMax-M4`, `MiniMax-M4-Highspeed` | 5/0.3/20; 10/0.6/40 | [Tariff](https://platform.minimax.cn/docs/pricing/overview), [capability matrix](https://platform.minimax.cn/docs/guides/text-models-matrix); catalogue only; native transport remains unimplemented |
| Ali / AliBailian | `qwen4-35b-a3b` | 0.4/0.02/2.4 | [Official model card](https://help.aliyun.com/zh/model-studio/qwen4-35b-a3b); native text route and compatible multimodal route; distinct explicit-write rates left inactive pending TTL settlement qualification |
| Ali / AliBailian | `qwen3.7-text-embedding`, `qwen3.7-text-embedding-flash` | 0.5; 0.125 input only | [Standard](https://help.aliyun.com/zh/model-studio/qwen3-7-text-embedding), [Flash](https://help.aliyun.com/zh/model-studio/qwen3-7-text-embedding-flash), [synchronous API](https://help.aliyun.com/zh/model-studio/text-embedding-synchronous-api); no asynchronous batch discount |
| AliBailian | `antdigital/ling-3.2-air` | 0.5/0.1/1.5 | [Host card](https://help.aliyun.com/zh/model-studio/ling-3-2-air-by-antdigital) |
| AliBailian | `MiniMax/MiniMax-M4` | 5/0.3/20 | [Host card](https://help.aliyun.com/zh/model-studio/minimax-m4) |
| AliBailian | `stepfun/step-5` | 7/0.7/20 | [Host card](https://help.aliyun.com/zh/model-studio/step-5) |
| AliBailian | `glm-5.4` | 8/2/28 | [Host card](https://help.aliyun.com/zh/model-studio/glm-5-4); not the existing supplier-prefixed ID |
| AliBailian | `vanchin/deepseek-v4.1-flash-1017`, `vanchin/deepseek-v4.1-flash-1214` | 2/0.04/8 each | [Supplier host card](https://help.aliyun.com/zh/model-studio/deepseek-v4-1-flash-by-vanchin); flat tariff, not the directly hosted peak/off-peak schedule |
| Baidu v2 | `glm-5.4`, `minimax-m4` | 8/2/28; 5/0.3/20 | [Model IDs](https://cloud.baidu.com/doc/qianfan/s/rmh4stp0j), [tariff](https://cloud.baidu.com/doc/qianfan/s/wmh4sv6ya); no cross-provider controls inferred |
| Doubao | `doubao-seed-evolving` | 3/0.15/15 | [Pricing](https://docs.volcengine.com/docs/ark/model-pricing?lang=zh), [release notes](https://docs.volcengine.com/docs/ark/model-release-announcement?lang=zh); new audio input tariff 45/2.25 |

## Unchanged or separate qualification required

- Baichuan: [official pricing](https://platform.baichuan-ai.com/prices) advertises Tongue, but its [distinct API](https://platform.baichuan-ai.com/docs-v2/tongue) is not a qualified generic chat route. No guessed API ID or limits.
- Baidu legacy v1: [separate protocol](https://cloud.baidu.com/doc/qianfan/s/rmse4vxp8); no v2 IDs copied into it.
- Alibaba directly hosted and Qianfan DeepSeek 1214 tariffs involve newer weekday/holiday timing; the Alibaba schedule uses response completion. Do not copy earlier request-time schedules or a separate supplier's flat price. Existing direct-host schedules require a separate timing review. Ark Kimi also publishes a separate explicit cache-write tariff; do not infer a native provider's settlement semantics.
- Lingyiwanwu: public [site](https://platform.lingyiwanwu.com) did not expose a usable authoritative current catalog; existing IDs unchanged.
- StepFun: [direct PAYG rates](https://platform.stepfun.com/docs/zh/guides/pricing/details) confirm existing Step-5 and Step-3.7-Flash; new audio APIs need separate metering/transport qualification.
- Tencent: [official Hunyuan API](https://cloud.tencent.com/document/product/1729/97733); no additional verified ID copied into the legacy signed route.
- Xunfei: [Spark WebSocket](https://www.xfyun.cn/doc/spark/Web.html), [X1 HTTP](https://www.xfyun.cn/doc/spark/X1http.html); current MaaS does not establish compatibility with either existing legacy adapter.
- Zhipu and Z.AI: existing GLM-5.4 prices confirmed, separate currencies retained ([CNY](https://docs.bigmodel.cn/cn/guide/start/pricing), [USD](https://docs.z.ai/guides/overview/pricing)).
- MiniMax internal encrypted-replay protocol is not registered as generic chat. Qwen Omni/image/audio generation have independent usage meters and require route qualification; no speculative registrations.

Legacy aliases remain unchanged. Local tests establish catalog metadata and existing wire-conversion semantics only.
