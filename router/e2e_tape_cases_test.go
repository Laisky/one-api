package router

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"strings"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
)

// tapeMissingModel is a model that no provider has.
const tapeMissingModel = "glm-tape-missing"

// tapePrice is a published price in USD per 1M tokens, and fee in USD per search.
type tapePrice struct{ in, cached, write, write1h, out, fee float64 }

// tapeReceipt is the usage a provider reported for one exchange.
type tapeReceipt struct{ in, cached, write, write1h, out, searches, usd float64 }

// tapeProvider is a provider with a channel and the cases recorded with it.
type tapeProvider struct {
	name string
	kind int
	base string
	// config is the channel config; a value that starts with "tape-" stands for an account
	// name, which only the key file has.
	config map[string]any
	// model answers the text and tool cases and price is what it costs.
	model string
	price tapePrice
	// operatorPrice makes price the channel's own price, for a model whose published price
	// depends on the time of day.
	operatorPrice bool
	modelConfigs  string
	// pause is the time between two requests while recording, for an account with a low limit.
	pause time.Duration
	// extra holds further cases and prices the prices of their models.
	extra  map[string]func(*tapeRun)
	prices map[string]tapePrice
}

// yuan converts a price in CNY. Parameters: price is CNY per 1M tokens.
func yuan(price float64) float64 { return price / 7 }

// tapeProviders returns every provider with recorded traffic. It takes no parameters.
func tapeProviders() []tapeProvider {
	providers := []tapeProvider{
		{name: "openai", kind: channeltype.OpenAI, base: e2eNativeOpenAIBase, model: "gpt-5.4-nano", price: tapePrice{in: 0.2, cached: 0.02, out: 1.25},
			prices: map[string]tapePrice{"text-embedding-3-small": {in: 0.02}, "gpt-5.4-mini": {in: 0.75, cached: 0.075, out: 4.5, fee: 0.01}},
			extra: map[string]func(*tapeRun){
				"embedding":  tapeEmbedding("text-embedding-3-small", 8),
				"web_search": tapeSearch("gpt-5.4-mini"),
			}},
		{name: "anthropic", kind: channeltype.Anthropic, base: "https://api.anthropic.com", model: "claude-haiku-5-5",
			price: tapePrice{in: 0.1, cached: 0.01, write: 0.125, write1h: 0.2, out: 0.5, fee: 0.01},
			extra: map[string]func(*tapeRun){
				"web_search":  tapeSearch("claude-haiku-5-5"),
				"cache_write": tapeClaudeCache("claude-haiku-5-5"),
			}},
		// https://console.groq.com/docs/model/openai/gpt-oss-20b quotes $0.17/$0.36 per million;
		// https://console.groq.com/docs/prompt-caching specifies the exact 50% cache discount.
		{name: "groq", kind: channeltype.Groq, base: "https://api.groq.com/openai", model: "openai/gpt-oss-20b", price: tapePrice{in: 0.17, cached: 0.085, out: 0.36}},
		{name: "deepseek", kind: channeltype.DeepSeek, base: "https://api.deepseek.com", model: "deepseek-flash", price: tapePrice{in: 0.14, cached: 0.014, out: 0.56}, operatorPrice: true},
		{name: "cloudflare", kind: channeltype.Cloudflare, base: "https://api.cloudflare.com", config: map[string]any{"user_id": "tape-account"},
			model: "@cf/meta/llama-3.3-70b-instruct-fp8-fast", price: tapePrice{in: 0.293, cached: 0.293, out: 2.253},
			prices: map[string]tapePrice{"@cf/baai/bge-m3": {in: 0.012}},
			extra:  map[string]func(*tapeRun){"embedding": tapeEmbedding("@cf/baai/bge-m3", 0)}},
		{name: "vertexai", kind: channeltype.VertextAI, config: map[string]any{"region": "us-central1", "vertex_ai_project_id": "tape-project", "vertex_ai_adc": "tape-adc"},
			model: "gemini-3.1-flash-lite", price: tapePrice{in: 0.25, cached: 0.025, out: 1.5},
			prices: map[string]tapePrice{"gemini-embedding-2": {in: 0.2}},
			extra:  map[string]func(*tapeRun){"embedding": tapeEmbedding("gemini-embedding-2", 128)}},
		// Current OpenRouter model-list quote (2027-01-02), USD per 1M tokens.
		// The recorded provider receipt still supplies the independent historical cost floor.
		{name: "openrouter", kind: channeltype.OpenRouter, base: "https://openrouter.ai/api", model: "openai/gpt-oss-20b", price: tapePrice{in: 0.03, cached: 0.03, out: 0.13}},
		{name: "xai", kind: channeltype.XAI, base: "https://api.x.ai", model: "grok-4.20-0309-non-reasoning", price: tapePrice{in: 1.25, cached: 0.2, out: 2.5}},
		{name: "cohere", kind: channeltype.Cohere, base: "https://api.cohere.ai", model: "command-r7b-12-2024", price: tapePrice{in: 0.0375, cached: 0.0375, out: 0.15},
			prices: map[string]tapePrice{"embed-v4.0": {in: 0.12}, "rerank-v3.5": {fee: 0.002}},
			extra: map[string]func(*tapeRun){
				"embedding": tapeEmbedding("embed-v4.0", 256),
				"rerank": func(r *tapeRun) {
					r.send("/v1/rerank", `{"model":"rerank-v3.5","query":"What is a cat?","documents":["A cat is an animal.","Paris is a city."],"top_n":1}`)
				},
			}},
		{name: "moonshot", kind: channeltype.Moonshot, base: "https://api.moonshot.cn", model: "kimi-k2.6", price: tapePrice{in: yuan(6.5), cached: yuan(1.1), out: yuan(27)}, pause: 21 * time.Second},
		{name: "zhipu", kind: channeltype.Zhipu, base: "https://open.bigmodel.cn", model: "glm-5.3-flash", price: tapePrice{in: yuan(0.8), cached: yuan(0.23), out: yuan(2.8)}},
		{name: "fireworks", kind: channeltype.Fireworks, base: "https://api.fireworks.ai/inference", model: "accounts/fireworks/models/glm-5p3-flash", price: tapePrice{in: 0.15, cached: 0.03, out: 0.5}},
	}
	for i := range providers {
		p := &providers[i]
		configs := map[string]any{tapeMissingModel: map[string]float64{"ratio": 1}}
		if p.operatorPrice {
			configs[p.model] = map[string]float64{"ratio": p.price.in / 2, "cached_input_ratio": p.price.cached / 2, "completion_ratio": p.price.out / p.price.in}
		}
		raw, _ := json.Marshal(configs)
		p.modelConfigs = string(raw)
	}
	return providers
}

// models returns the model list of the channel.
func (p tapeProvider) models() string {
	names := []string{p.model, tapeMissingModel}
	for name := range p.prices {
		names = append(names, name)
	}
	return strings.Join(names, ",")
}

// cases returns the tests of a provider: text, a tool loop and an error in every protocol,
// buffered and streamed, and what only this provider has.
func (p tapeProvider) cases() map[string]func(*tapeRun) {
	cases := map[string]func(*tapeRun){}
	for _, protocol := range e2eProtocols {
		for _, stream := range []bool{false, true} {
			name := protocol
			if stream {
				name += "_stream"
			}
			cases[name] = func(r *tapeRun) {
				path, body := tapeRequestBody(protocol, p.model, stream, "Reply with exactly: Hi", "")
				require.Contains(r.t, tapeText(r.send(path, body), protocol, stream), "Hi")
			}
			cases[name+"_tools"] = func(r *tapeRun) { tapeToolLoop(r, protocol, stream) }
		}
		cases[protocol+"_error"] = func(r *tapeRun) {
			path, body := tapeRequestBody(protocol, tapeMissingModel, false, "Hi", "")
			r.send(path, body)
			require.GreaterOrEqual(r.t, r.answers[0].Status, 400)
		}
	}
	maps.Copy(cases, p.extra)
	return cases
}

// tapeRequestBody returns the path and body of a client request. Parameters: protocol,
// model and stream select it, prompt is the user's text and extra is appended to the root.
func tapeRequestBody(protocol, model string, stream bool, prompt, extra string) (string, string) {
	if stream {
		extra += `,"stream":true`
	}
	if protocol == e2eResponses {
		return "/v1/responses", fmt.Sprintf(`{"model":%q,"input":[{"role":"user","content":%q}],"max_output_tokens":800%s}`, model, prompt, extra)
	}
	path := "/v1/chat/completions"
	if protocol == e2eMessages {
		path = "/v1/messages"
	}
	return path, fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"max_tokens":800%s}`, model, prompt, extra)
}

// tapeEmbedding returns a case that embeds two texts. Parameters: model embeds them and
// dimensions is the size the client asks for, 0 for the size that the model has.
func tapeEmbedding(model string, dimensions int) func(*tapeRun) {
	extra := ""
	if dimensions > 0 {
		extra = fmt.Sprintf(`,"dimensions":%d`, dimensions)
	}
	return func(r *tapeRun) {
		var answer struct {
			Data []struct {
				Index     int       `json:"index"`
				Embedding []float64 `json:"embedding"`
			} `json:"data"`
		}
		require.NoError(r.t, json.Unmarshal([]byte(r.send("/v1/embeddings", `{"model":"`+model+`","input":["a cat","a dog"]`+extra+`}`)), &answer))
		require.Len(r.t, answer.Data, 2)
		for i, item := range answer.Data {
			require.Equal(r.t, i, item.Index)
			require.NotEmpty(r.t, item.Embedding)
			if dimensions > 0 {
				require.Len(r.t, item.Embedding, dimensions)
			}
		}
	}
}

// tapeSearch returns a case that lets the provider search the web for a Chat client.
// Parameters: model answers.
func tapeSearch(model string) func(*tapeRun) {
	return func(r *tapeRun) {
		path, body := tapeRequestBody(e2eChat, model, true, "Use web search with the query 'IANA example domain'. Then answer with one word.", `,"web_search_options":{"search_context_size":"low"}`)
		require.NotEmpty(r.t, tapeText(r.send(path, body), e2eChat, true))
		require.Positive(r.t, r.receipt(r.tape.Exchanges[0]).searches)
	}
}

// tapeClaudeCache returns a case that writes and then reads a cached prompt. Parameters:
// model answers.
func tapeClaudeCache(model string) func(*tapeRun) {
	return func(r *tapeRun) {
		// The time of the recording keeps an earlier recording out of the provider's cache.
		rules := r.tape.Recorded + strings.Repeat(" Always answer politely, briefly and in English.", 520)
		body := fmt.Sprintf(`{"model":%q,"max_tokens":50,"system":[{"type":"text","text":%q,"cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[{"role":"user","content":"Reply with exactly: Hi"}]}`, model, rules)
		r.send("/v1/messages", body)
		r.send("/v1/messages", body)
		write, read := r.receipt(r.tape.Exchanges[0]), r.receipt(r.tape.Exchanges[1])
		require.Positive(r.t, write.write1h)
		require.Equal(r.t, write.write1h, read.cached)
	}
}

// requireCharges checks that every request cost what the provider's receipts cost.
func (r *tapeRun) requireCharges() {
	r.t.Helper()
	first := 0
	for i, end := range r.calls {
		var usd float64
		var receipts []tapeReceipt
		for _, exchange := range r.tape.Exchanges[first:end] {
			if exchange.Status >= 400 || strings.HasSuffix(exchange.URL, ":countTokens") {
				continue
			}
			got := r.receipt(exchange)
			usd += max(got.usd, got.cost(r.price(exchange)))
			receipts = append(receipts, got)
		}
		require.InDelta(r.t, math.Ceil(usd*500_000-1e-6), float64(r.charges[i]), 0, "request %d: receipts %+v", i+1, receipts)
		first = end
	}
}

// cost returns what a receipt costs in USD. Parameters: price is the published price.
func (u tapeReceipt) cost(price tapePrice) float64 {
	return (u.in*price.in+u.cached*price.cached+u.write*price.write+u.write1h*price.write1h+u.out*price.out)/1e6 + u.searches*price.fee
}

// price returns the price of the model that a request names. Parameters: exchange holds the
// request.
func (r *tapeRun) price(exchange *tapeExchange) tapePrice {
	for name, price := range r.provider.prices {
		if strings.Contains(string(exchange.Request), `"`+name+`"`) || strings.Contains(exchange.URL, name) {
			return price
		}
	}
	return r.provider.price
}

// receipt reads the usage from the provider's own answer, without the gateway's code.
// Parameters: exchange holds the answer. Returns: the largest value of every counter, since
// a stream repeats its running totals.
func (r *tapeRun) receipt(exchange *tapeExchange) tapeReceipt {
	total := map[string]float64{}
	for _, event := range tapeEvents(exchange.body()) {
		tapeCount(event, "", total)
	}
	pick := func(names ...string) float64 {
		for _, name := range names {
			if total[name] > 0 {
				return total[name]
			}
		}
		return 0
	}
	got := tapeReceipt{
		in:       pick("usage.prompt_tokens", "usage.input_tokens", "usage.billed_units.input_tokens", "meta.billed_units.input_tokens", "usageMetadata.promptTokenCount") + total["usageMetadata.toolUsePromptTokenCount"],
		cached:   pick("usage.prompt_tokens_details.cached_tokens", "usage.input_tokens_details.cached_tokens", "usage.input_token_details.cached_tokens", "usage.cache_read_input_tokens", "usageMetadata.cachedContentTokenCount"),
		write1h:  total["usage.cache_creation.ephemeral_1h_input_tokens"],
		write:    total["usage.cache_creation.ephemeral_5m_input_tokens"],
		out:      cmp.Or(pick("usage.completion_tokens", "usage.output_tokens", "usage.billed_units.output_tokens"), total["usageMetadata.candidatesTokenCount"]+total["usageMetadata.thoughtsTokenCount"]),
		searches: pick("usage.server_tool_use.web_search_requests", "meta.billed_units.search_units", "tool_usage.web_search.num_requests"),
		usd:      total["usage.cost"],
	}
	if total["usage.cache_read_input_tokens"] == 0 {
		// Every provider but Anthropic counts cached tokens as part of the input.
		got.in -= got.cached
	}
	if exchange.Header[tapeNeurons] != "" && got.in == 0 {
		var neurons float64
		_, err := fmt.Sscan(exchange.Header[tapeNeurons], &neurons)
		require.NoError(r.t, err)
		got.usd = neurons * 0.011 / 1000
	}
	return got
}

// tapeEvents decodes an answer. Parameters: body is a JSON object or a stream of events.
func tapeEvents(body string) []map[string]any {
	var events []map[string]any
	for _, line := range append([]string{body}, strings.Split(body, "\n")...) {
		var event map[string]any
		if json.Unmarshal([]byte(strings.TrimPrefix(strings.TrimSpace(line), "data:")), &event) == nil {
			events = append(events, event)
		}
	}
	return events
}

// tapeCount keeps the largest value of every number below a usage member. Parameters: value
// is a decoded JSON value, path where it is below the usage and total takes the numbers.
func tapeCount(value any, path string, total map[string]float64) {
	switch value := value.(type) {
	case float64:
		total[path] = max(total[path], value)
	case []any:
		for _, item := range value {
			tapeCount(item, "", total)
		}
	case map[string]any:
		for name, member := range value {
			switch {
			case path != "":
				tapeCount(member, path+"."+name, total)
			case name == "usage", name == "usageMetadata", name == "meta", name == "tool_usage":
				tapeCount(member, name, total)
			default:
				if _, number := member.(float64); !number {
					tapeCount(member, "", total)
				}
			}
		}
	}
}
