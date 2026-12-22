package anthropic

import (
	"context"
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"

	"github.com/Laisky/one-api/common/image"
	"github.com/Laisky/one-api/relay/model"
)

// maxRequestMediaBytes bounds the total base64 image bytes that user-message
// and tool-result images may add to one Claude request. Anthropic rejects
// request bodies over 32 MB, so a larger total could only fail upstream after
// every fetch.
const maxRequestMediaBytes = 24 << 20

// requestMediaBudget tracks one Claude request's remaining image bytes and the
// request context whose cancellation stops further fetches and interrupts a
// remote download in flight. A document adds nothing to it: its bytes arrive in
// the request body, whose size is limited before conversion.
type requestMediaBudget struct {
	ctx       context.Context
	remaining int
	// urlDocuments reports whether the platform reads documents by URL.
	urlDocuments bool
}

// newRequestMediaBudget returns a budget of limit bytes bound to ctx; a nil
// ctx is treated as context.Background.
func newRequestMediaBudget(ctx context.Context, limit int) *requestMediaBudget {
	if ctx == nil {
		ctx = context.Background()
	}
	return &requestMediaBudget{ctx: ctx, remaining: limit}
}

// check reports whether size more bytes fit and the request is still live. It
// returns a validation error when the request was cancelled or the images of
// the request would exceed the per-request byte limit.
func (b *requestMediaBudget) check(size int) error {
	if b == nil {
		return nil
	}
	if err := b.ctx.Err(); err != nil {
		return errors.Wrap(err, "validation failed: request cancelled while loading images")
	}
	if size > b.remaining {
		return errors.Errorf("validation failed: images exceed %d MiB per request", maxRequestMediaBytes>>20)
	}
	return nil
}

// reserve charges size bytes against the budget after check succeeds. It
// returns the same errors as check.
func (b *requestMediaBudget) reserve(size int) error {
	if err := b.check(size); err != nil {
		return err
	}
	if b != nil {
		b.remaining -= size
	}
	return nil
}

// context returns the request context fetches must honor.
func (b *requestMediaBudget) context() context.Context {
	if b == nil {
		return context.Background()
	}
	return b.ctx
}

// load fetches one image through the shared, size-limited and SSRF-guarded
// image loader and charges it against the budget. Parameters: url is a data
// URL or a public http(s) URL. Returns the MIME type and base64 payload, or a
// validation error when the image cannot be loaded, the request was cancelled
// (the error wraps the context error), or the budget is exhausted.
func (b *requestMediaBudget) load(url string) (mimeType, data string, err error) {
	// A data URL is already in memory; reject it before decoding when it alone
	// exceeds what is left. Remote images are charged after the download.
	precheck := 0
	if strings.HasPrefix(url, "data:") {
		precheck = len(url)
	}
	if err := b.check(precheck); err != nil {
		return "", "", err
	}
	mimeType, data, err = image.GetImageFromUrlWithContext(b.context(), url)
	if err != nil {
		if ctxErr := b.context().Err(); ctxErr != nil && !errors.Is(err, ctxErr) {
			// The transport may report cancellation as a generic I/O failure;
			// keep the cancellation visible to callers that classify it.
			return "", "", errors.Wrapf(ctxErr, "validation failed: load image: %v", err)
		}
		return "", "", errors.Wrap(err, "validation failed: load image")
	}
	if err := b.reserve(len(data)); err != nil {
		return "", "", err
	}
	return mimeType, data, nil
}

// convertToolResultMediaBlocks rebuilds the content of a Claude tool_result
// block from the ordered parts of a tool message. Text parts become text blocks
// (empty ones are dropped because Claude rejects them), image_url parts become
// base64 image blocks through the shared, size-limited and SSRF-guarded image
// fetcher used for user-message images, and file parts become the document or
// image block Claude documents for their type. Parameters: budget bounds the
// request's total image bytes and stops fetching once the request is cancelled;
// parts are the tool message's parts. Returns: the blocks, or nil when the parts
// carry no image or file so the caller keeps the historical string content; an
// error when a part cannot be loaded, is unreadable for Claude, or the budget is
// exhausted.
func convertToolResultMediaBlocks(budget *requestMediaBudget, parts []model.MessageContent) ([]Content, error) {
	if !slices.ContainsFunc(parts, func(part model.MessageContent) bool { return part.Type != model.ContentTypeText }) {
		return nil, nil
	}
	blocks, err := budget.blocks(parts)
	if err != nil {
		return nil, err
	}
	for index := range blocks {
		// The tool_result block carries the control; see toolResultCacheControl.
		blocks[index].CacheControl = nil
	}
	return blocks, nil
}
