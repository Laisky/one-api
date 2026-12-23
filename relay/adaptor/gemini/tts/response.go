package tts

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
)

// Receipt states what a response with status 200 proves about Google's work,
// including work accepted before a disconnect and work without usable audio.
type Receipt struct {
	// PromptTokens, OutputTokens and CachedTokens are the billed counts as far as the
	// response reports them. OutputTokens includes thinking and, without a final
	// count, the audio that arrived.
	PromptTokens int
	OutputTokens int
	CachedTokens int
	AudioBytes   int
	// Accepted tells that usable audio arrived.
	Accepted bool
	// UsageComplete tells that the counts are the final ones of the provider.
	UsageComplete   bool
	EstimatedOutput bool
	// PromptUnknown and OutputUnknown mark a count that the response neither reports
	// nor lets the gateway measure.
	PromptUnknown bool
	OutputUnknown bool
	// Unbilled marks an answer that the Gemini API does not charge for. Its counts may
	// still be set, for a provider with other rules.
	// https://ai.google.dev/gemini-api/docs/billing#am-i-charged-for-failed-requests
	Unbilled bool
	// Truncated marks a valid terminal MAX_TOKENS response, not a failed receipt.
	Truncated bool
	// EncodingFailed tells that the gateway could not convert the finished audio. The
	// provider's work is charged and must not be replayed.
	EncodingFailed bool
}

// usageSnapshot contains cumulative token counters, never per-chunk increments.
type usageSnapshot struct {
	Prompt   *int `json:"promptTokenCount"`
	Output   *int `json:"candidatesTokenCount"`
	Thoughts *int `json:"thoughtsTokenCount"`
	Cached   *int `json:"cachedContentTokenCount"`
}

// envelope models only the native fields needed for a speech receipt.
type envelope struct {
	Error          json.RawMessage `json:"error"`
	PromptFeedback struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	Candidates []struct {
		Index        int    `json:"index"`
		FinishReason string `json:"finishReason"`
		Content      struct {
			Parts []struct {
				Text       string `json:"text"`
				InlineData *struct {
					MIME string `json:"mimeType"`
					Data string `json:"data"`
				} `json:"inlineData"`
			} `json:"parts"`
		} `json:"content"`
	} `json:"candidates"`
	Usage *usageSnapshot `json:"usageMetadata"`
}

// decoder accumulates bounded audio and authoritative cumulative usage for one request.
type decoder struct {
	plan    *Plan
	receipt Receipt
	// candidates and thoughts are the two parts of the output count.
	candidates, thoughts int
	havePrompt           bool
	haveOutput           bool
	terminal             bool
	finalUsage           bool
	// started tells that a chunk arrived; stopped that Google ended the generation
	// without a regular finish; unusable that a complete event holds no valid speech.
	started, stopped, unusable bool
	deliver                    func([]byte) error
}

// updateUsage records one cumulative snapshot. Parameter u may be nil. Counters are
// kept at their highest reported value and an impossible cache count is ignored,
// because the snapshot also prices a response that is refused. Returns: an error for
// a snapshot that is out of bounds or regresses, whose counts are not final.
func (d *decoder) updateUsage(u *usageSnapshot) error {
	if u == nil {
		return nil
	}
	valid := true
	count := func(current int, reported *int, limit int) int {
		if reported == nil {
			return current
		}
		valid = valid && *reported >= current && *reported <= limit
		return max(current, *reported)
	}
	r := &d.receipt
	r.PromptTokens = count(r.PromptTokens, u.Prompt, MaxInputTokens)
	d.candidates = count(d.candidates, u.Output, d.plan.OutputLimit)
	d.thoughts = count(d.thoughts, u.Thoughts, d.plan.OutputLimit)
	r.OutputTokens = d.candidates + d.thoughts
	valid = valid && r.OutputTokens <= d.plan.OutputLimit
	if u.Cached != nil {
		possible := *u.Cached >= 0 && *u.Cached <= r.PromptTokens
		valid = valid && possible && *u.Cached >= r.CachedTokens
		r.CachedTokens = 0
		if possible {
			r.CachedTokens = *u.Cached
		}
	}
	d.havePrompt = d.havePrompt || u.Prompt != nil && *u.Prompt >= 0
	d.haveOutput = d.haveOutput || u.Output != nil && *u.Output >= 0
	if !valid {
		return errors.New("invalid or regressing Gemini speech usage")
	}
	return nil
}

// stop records an answer that Google ended without a regular finish. Parameters:
// usage is the snapshot of the stopping event, whose output Google does not bill, and
// inputBilled tells that the input is billed even if no chunk arrived before. It
// returns nothing.
func (d *decoder) stop(usage *usageSnapshot, inputBilled bool) {
	d.stopped = true
	if usage != nil {
		// The client gets the stop itself, not a complaint about its counters.
		_ = d.updateUsage(&usageSnapshot{Prompt: usage.Prompt, Cached: usage.Cached})
	}
	d.receipt.Unbilled = !inputBilled && !d.started
}

// checkCandidates validates the shape of one event. Parameter value is the event.
// Returns: an error for an event that is not a single speech candidate.
func checkCandidates(value *envelope) error {
	if len(value.Candidates) > 1 {
		return errors.New("speech requires exactly one upstream candidate")
	}
	for _, candidate := range value.Candidates {
		if candidate.Index != 0 {
			return errors.New("unexpected speech candidate index")
		}
		if len(candidate.Content.Parts) > 4096 {
			return errors.New("too many speech response parts")
		}
	}
	return nil
}

// consume validates one native event and accounts audio before attempting downstream
// delivery. Parameter body is the event. The usage of an event is recorded before its
// content is judged, because Google bills a refused answer by it. Returns: an error
// for an answer that is not speech or could not be delivered.
func (d *decoder) consume(body []byte) error {
	var value envelope
	if err := json.Unmarshal(body, &value); err != nil {
		return errors.Wrap(err, "decode Gemini speech receipt")
	}
	if len(bytes.TrimSpace(body)) == 0 || bytes.Equal(bytes.TrimSpace(body), []byte("null")) {
		return errors.New("empty Gemini speech receipt")
	}
	if len(value.Error) > 0 && !bytes.Equal(value.Error, []byte("null")) {
		d.stop(value.Usage, false)
		return errors.New("Gemini rejected speech generation")
	}
	if value.PromptFeedback.BlockReason != "" && value.PromptFeedback.BlockReason != "BLOCK_REASON_UNSPECIFIED" {
		d.stop(value.Usage, false)
		return errors.New("Gemini blocked speech generation")
	}
	for _, candidate := range value.Candidates {
		switch candidate.FinishReason {
		case "", "FINISH_REASON_UNSPECIFIED", "STOP", "MAX_TOKENS", "CONTINUATION":
		default:
			d.stop(value.Usage, candidate.FinishReason == "SAFETY")
			return errors.New("Gemini did not accept speech generation")
		}
	}
	usageErr := d.updateUsage(value.Usage)
	d.started = d.started || len(value.Candidates) > 0
	contentErr := checkCandidates(&value)
	if contentErr == nil {
		var err error
		if contentErr, err = d.consumeAudio(&value); err != nil {
			return errors.WithStack(err)
		}
	}
	for _, candidate := range value.Candidates {
		if candidate.FinishReason == "STOP" || candidate.FinishReason == "MAX_TOKENS" {
			// A token limit terminates valid audio; keep it for buffered codecs and
			// continue reading any trailing authoritative usage event.
			d.terminal = true
			d.receipt.Truncated = candidate.FinishReason == "MAX_TOKENS"
		}
	}
	if usageErr != nil {
		return usageErr
	}
	if d.terminal && value.Usage != nil && value.Usage.Prompt != nil && value.Usage.Output != nil {
		d.finalUsage = true
	}
	d.unusable = contentErr != nil
	return contentErr
}

// consumeAudio decodes and delivers the audio of one event. Parameter value is the
// event, with at most one candidate. Returns: the reason that its content is not
// valid speech, and an error that ends the response before its final usage: a failed
// delivery or audio after the end.
func (d *decoder) consumeAudio(value *envelope) (contentErr, err error) {
	for _, candidate := range value.Candidates {
		for _, part := range candidate.Content.Parts {
			if part.Text != "" {
				return errors.New("speech model returned text instead of audio"), nil
			}
			if part.InlineData == nil {
				continue
			}
			if d.terminal {
				return nil, errors.New("audio received after terminal speech event")
			}
			raw := part.InlineData
			if len(raw.Data) > ((MaxAudioBytes+4098)/3)*4 {
				return errors.New("speech audio part exceeds size limit"), nil
			}
			data, err := base64.StdEncoding.Strict().DecodeString(raw.Data)
			if err != nil {
				return errors.New("invalid base64 speech audio"), nil
			}
			pcm, err := decodeAudio(data, raw.MIME)
			if err != nil {
				return err, nil
			}
			previous := d.receipt.AudioBytes
			d.receipt.AudioBytes += len(pcm)
			if len(pcm) > MaxAudioBytes-previous || len(pcm) > d.plan.OutputLimit*pcmBytesPerToken-previous {
				return errors.New("speech audio exceeds requested output budget"), nil
			}
			d.receipt.Accepted = true
			if err := d.deliver(pcm); err != nil {
				return nil, errors.Wrap(err, "deliver speech audio")
			}
		}
	}
	return nil, nil
}

// result returns the receipt so far. Parameter completed tells that the response was
// read to its end. Returns: final counts, or an explicitly incomplete receipt whose
// output covers the audio that arrived.
func (d *decoder) result(completed bool) Receipt {
	out := d.receipt
	measured := out.AudioBytes > 0
	if d.stopped {
		out.UsageComplete = d.havePrompt && (d.haveOutput || !measured)
	} else {
		out.UsageComplete = completed && d.finalUsage && out.PromptTokens > 0 && (out.OutputTokens > 0 || !measured)
		out.OutputUnknown = !d.haveOutput && !measured
	}
	out.PromptUnknown = !d.havePrompt
	if !out.UsageComplete && measured {
		out.OutputTokens = max(out.OutputTokens, (out.AudioBytes+pcmBytesPerToken-1)/pcmBytesPerToken)
		out.EstimatedOutput = true
	}
	return out
}

// readEvents consumes bounded native SSE frames, including multiline data and comments.
func readEvents(body io.Reader, consume func([]byte) error) error {
	limited := &io.LimitedReader{R: body, N: maxWireBytes + 1}
	scan := bufio.NewScanner(limited)
	scan.Buffer(make([]byte, 64<<10), maxWireBytes+1)
	var event strings.Builder
	flush := func() error {
		if event.Len() == 0 {
			return nil
		}
		data := strings.TrimSuffix(event.String(), "\n")
		event.Reset()
		if data == "[DONE]" {
			return errors.New("unexpected OpenAI terminator in Gemini speech stream")
		}
		return consume([]byte(data))
	}
	for scan.Scan() {
		if limited.N <= 0 {
			return errors.New("speech stream exceeds 64 MiB")
		}
		line := strings.TrimSuffix(scan.Text(), "\r")
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			data := strings.TrimPrefix(line[5:], " ")
			if event.Len()+len(data)+1 > maxWireBytes {
				return errors.New("speech event exceeds size limit")
			}
			event.WriteString(data)
			event.WriteByte('\n')
		}
	}
	if err := scan.Err(); err != nil {
		return errors.Wrap(err, "read Gemini speech stream")
	}
	if limited.N <= 0 {
		return errors.New("speech stream exceeds 64 MiB")
	}
	return flush()
}

// readBody consumes a bounded response that is one JSON event. Parameters: body is the
// response and consume takes the event. Returns: the error of reading or of consume.
func readBody(body io.Reader, consume func([]byte) error) error {
	data, err := io.ReadAll(io.LimitReader(body, maxWireBytes+1))
	if err != nil {
		return errors.WithStack(err)
	}
	if len(data) > maxWireBytes {
		return errors.New("speech response exceeds 64 MiB")
	}
	return consume(data)
}

// responseType checks the Content-Type of a response. Parameter header is its value.
// Returns: the media type and an error for one that the request did not ask for.
func (p *Plan) responseType(header string) (string, error) {
	contentType, _, err := mime.ParseMediaType(header)
	switch {
	case err != nil:
		return contentType, errors.New("invalid Gemini speech response Content-Type")
	case p.UpstreamStream && contentType != "text/event-stream":
		return contentType, errors.New("Gemini speech streaming response is not SSE")
	case !p.UpstreamStream && contentType != "application/json":
		return contentType, errors.New("Gemini speech response is not JSON")
	}
	return contentType, nil
}

// Forward converts a native response into standard binary audio or speech SSE events.
// PCM at speed 1 is delivered incrementally. Container/codec conversions are bounded
// and buffered. The returned receipt survives upstream errors and downstream
// disconnects, and it is read from every response, including one that the client does
// not get because of its Content-Type.
func (p *Plan) Forward(ctx context.Context, resp *http.Response, w http.ResponseWriter, onReceipt func(Receipt)) (Receipt, error) {
	emitter := &speechEmitter{writer: w, plan: p}
	var pcm bytes.Buffer
	incremental := p.Stream && p.Format == "pcm" && p.Speed == 1
	contentType, typeErr := p.responseType(resp.Header.Get("Content-Type"))
	d := &decoder{plan: p}
	d.deliver = func(data []byte) error {
		if typeErr != nil {
			return nil
		}
		if onReceipt != nil {
			onReceipt(d.result(false))
		}
		if err := ctx.Err(); err != nil {
			return errors.WithStack(err)
		}
		if incremental {
			return emitter.audio(data)
		}
		_, err := pcm.Write(data)
		return errors.WithStack(err)
	}
	read := readBody
	if contentType == "text/event-stream" {
		read = readEvents
	}
	err := read(resp.Body, d.consume)
	if err == nil && (!d.terminal || !d.receipt.Accepted) {
		err = errors.New("Gemini speech ended without a complete audio receipt")
	}
	result := d.result(err == nil || d.unusable)
	if !d.started && p.UpstreamStream && ctx.Err() != nil {
		result.Unbilled = true // a stream that the client left before its first chunk
	}
	if typeErr != nil {
		err = typeErr
	}
	if err == nil && !incremental {
		var audio []byte
		if audio, err = p.encode(ctx, pcm.Bytes()); err == nil {
			if result.Truncated {
				w.Header().Set("X-Gemini-Finish-Reason", "MAX_TOKENS")
			}
			err = emitter.audio(audio)
		} else if ctxErr := ctx.Err(); ctxErr != nil {
			err = errors.WithStack(ctxErr) // the client left, which is no fault of the encoder
		} else {
			result.EncodingFailed = true
		}
	}
	if err == nil {
		err = emitter.done(result)
	}
	if err != nil && emitter.started && p.SSE {
		// Do not expose upstream error messages, transcript, style, or voice credentials.
		if writeErr := emitter.event("error", map[string]any{"type": "error", "error": map[string]string{"code": "audio_stream_incomplete", "message": "Speech generation did not complete."}}); writeErr != nil {
			return result, errors.Wrap(writeErr, "write speech terminal error")
		}
	}
	return result, errors.WithStack(err)
}

// speechEmitter is request-local and is only used on the caller's goroutine.
type speechEmitter struct {
	writer  http.ResponseWriter
	plan    *Plan
	started bool
}

// start commits only safe response headers when actual audio is ready to deliver.
func (e *speechEmitter) start() {
	if e.started {
		return
	}
	e.started = true
	e.writer.Header().Set("Cache-Control", "no-store")
	e.writer.Header().Set("X-Content-Type-Options", "nosniff")
	e.writer.Header().Set("Content-Type", speechFormats[e.plan.Format].contentType)
	if e.plan.SSE {
		e.writer.Header().Set("Content-Type", "text/event-stream")
		e.writer.Header().Set("X-Accel-Buffering", "no")
	}
	e.writer.WriteHeader(http.StatusOK)
}

// write sends bytes and treats a short write without an error as a failed delivery.
func (e *speechEmitter) write(data []byte) error {
	e.start()
	n, err := e.writer.Write(data)
	if err != nil {
		return errors.WithStack(err)
	}
	if n != len(data) {
		return errors.WithStack(io.ErrShortWrite)
	}
	if flush, ok := e.writer.(http.Flusher); ok && e.plan.Stream {
		flush.Flush()
	}
	return nil
}

// event emits one JSON SSE record without adding OpenAI chat-completion terminators.
func (e *speechEmitter) event(name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return errors.Wrap(err, "encode speech event")
	}
	return e.write([]byte("event: " + name + "\ndata: " + string(data) + "\n\n"))
}

// audio emits bounded chunks in the requested binary or SSE representation.
func (e *speechEmitter) audio(data []byte) error {
	for len(data) > 0 {
		chunk := data[:min(len(data), 32<<10)]
		var err error
		if e.plan.SSE {
			err = e.event("speech.audio.delta", map[string]string{"type": "speech.audio.delta", "audio": base64.StdEncoding.EncodeToString(chunk), "response_format": e.plan.Format})
		} else {
			err = e.write(chunk)
		}
		if err != nil {
			return err
		}
		data = data[len(chunk):]
	}
	return nil
}

// done emits exactly one success event after a terminal native receipt and successful delivery.
func (e *speechEmitter) done(receipt Receipt) error {
	if !e.plan.SSE {
		return nil
	}
	return e.event("speech.audio.done", map[string]any{
		"type": "speech.audio.done", "usage_complete": receipt.UsageComplete, "truncated": receipt.Truncated,
		"usage": map[string]any{"input_tokens": receipt.PromptTokens, "output_tokens": receipt.OutputTokens,
			"total_tokens":        receipt.PromptTokens + receipt.OutputTokens,
			"input_token_details": map[string]int{"text_tokens": receipt.PromptTokens, "audio_tokens": 0, "cached_tokens": receipt.CachedTokens}},
	})
}
