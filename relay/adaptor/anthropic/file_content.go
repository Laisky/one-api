package anthropic

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/Laisky/errors/v2"
	"github.com/gin-gonic/gin"

	"github.com/Laisky/one-api/relay/model"
)

const (
	// claudePDFMediaType is the only media type of a base64 document source.
	claudePDFMediaType = "application/pdf"
	// claudeTextMediaType is the only media type of a text document source.
	claudeTextMediaType = "text/plain"
	// maxDocumentTitleRunes is the longest document title Claude accepts.
	maxDocumentTitleRunes = 500
	// maxQuotedFileLabel bounds the caller-supplied names a refusal repeats.
	maxQuotedFileLabel = 128
	// fileSniffBytes is the prefix length http.DetectContentType inspects.
	fileSniffBytes = 512
)

// textFileMediaTypes lists the media types outside text/ whose files are plain
// text. Structured suffixes such as +json are recognized separately.
var textFileMediaTypes = map[string]bool{
	"application/json": true, "application/jsonl": true, "application/x-ndjson": true, "application/ndjson": true,
	"application/xml": true, "application/yaml": true, "application/x-yaml": true, "application/toml": true,
	"application/csv": true, "application/sql": true, "application/x-sh": true, "application/graphql": true,
	"application/javascript": true, "application/x-javascript": true, "application/typescript": true,
}

// FileBlock returns the Claude content block a file part of a Chat Completions or
// Responses request is sent as, so quota admission can price the same block
// before conversion. Parameters: c carries the attempt's metadata, which selects
// the hosting platform, and part is the file part. Returns: the block, or a
// refusal (HTTP 400) for a file Claude cannot read. Nothing is downloaded.
func FileBlock(c *gin.Context, part model.MessageContent) (Content, error) {
	budget := newRequestMediaBudget(context.Background(), maxRequestMediaBytes)
	budget.urlDocuments = requestProcessingPolicy(c).urlDocuments
	return fileContent(budget, part)
}

// fileContent converts a file part to the block Claude documents for its type: a
// document with a base64 source for a PDF, with a text source for plain text, with
// a url source where the platform reads one, and an image block for an image.
// Parameters: budget bounds the inline images of the request and states whether
// the platform reads document URLs; part carries exactly one of file_id,
// file_data and file_url. Returns: the block, or a validation error that never
// quotes the file.
// https://platform.claude.com/docs/en/build-with-claude/pdf-support
func fileContent(budget *requestMediaBudget, part model.MessageContent) (Content, error) {
	switch {
	case part.FileID != "":
		return Content{}, errors.New("validation failed: file_id refers to a file stored at OpenAI, which Claude cannot read; send the content in file_data")
	case part.FileURL != "":
		return fileURLContent(budget, part)
	case part.FileData == "":
		return Content{}, errors.New("validation failed: file requires file_data")
	}
	mediaType, data, err := fileMediaType(part)
	if err != nil {
		return Content{}, err
	}
	switch {
	case mediaType == claudePDFMediaType:
		size, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)))
		if err != nil {
			return Content{}, errors.Wrap(err, "validation failed: file_data is not valid base64")
		}
		if size == 0 {
			return Content{}, errors.New("validation failed: file_data is empty")
		}
		return documentContent(part, &ImageSource{Type: "base64", MediaType: claudePDFMediaType, Data: data}), nil
	case isTextFile(mediaType):
		text, err := base64.StdEncoding.DecodeString(data)
		if err != nil {
			return Content{}, errors.Wrap(err, "validation failed: file_data is not valid base64")
		}
		if len(bytes.TrimSpace(text)) == 0 {
			return Content{}, errors.New("validation failed: file_data is empty")
		}
		if !utf8.Valid(text) {
			return Content{}, errors.Errorf("validation failed: text file %s is not UTF-8", fileLabel(part.Filename))
		}
		return documentContent(part, &ImageSource{Type: "text", MediaType: claudeTextMediaType, Data: string(text)}), nil
	}
	switch mediaType {
	case "image/jpg":
		mediaType = "image/jpeg"
	case "image/jpeg", "image/png", "image/gif", "image/webp":
	default:
		return Content{}, errors.Errorf("validation failed: file %s has type %s, which Claude cannot read; send a PDF, a text file or a JPEG, PNG, GIF or WebP image",
			fileLabel(part.Filename), fileLabel(mediaType))
	}
	loadedType, data, err := budget.load("data:" + mediaType + ";base64," + data)
	if err != nil {
		return Content{}, errors.Wrap(err, "load image file")
	}
	return Content{Type: "image", Source: &ImageSource{Type: "base64", MediaType: loadedType, Data: data}}, nil
}

// fileURLContent converts a file_url part. Claude fetches the URL itself, so the
// gateway never does. Parameters: budget states whether the platform reads
// document URLs and part carries the URL. Returns: a document block, or a
// validation error for another platform, scheme or declared type.
func fileURLContent(budget *requestMediaBudget, part model.MessageContent) (Content, error) {
	if budget == nil || !budget.urlDocuments {
		return Content{}, errors.New("validation failed: Claude on this platform does not read file_url; send the content in file_data")
	}
	target, err := url.Parse(part.FileURL)
	if err != nil || target.Host == "" || (target.Scheme != "https" && target.Scheme != "http") {
		return Content{}, errors.New("validation failed: file_url must be an absolute http or https URL; otherwise send the content in file_data")
	}
	if declared := baseMediaType(part.MIMEType); declared != "" && declared != claudePDFMediaType {
		return Content{}, errors.Errorf("validation failed: Claude reads only PDF files by URL, not %s; send the content in file_data", fileLabel(declared))
	}
	return documentContent(part, &ImageSource{Type: "url", Url: part.FileURL}), nil
}

// documentContent returns a document block for source, titled with the file name
// of part when it has one.
func documentContent(part model.MessageContent, source *ImageSource) Content {
	title := []rune(strings.TrimSpace(part.Filename))
	return Content{Type: "document", Title: string(title[:min(len(title), maxDocumentTitleRunes)]), Source: source}
}

// fileMediaType splits file_data, a data URL or bare base64, into its media type
// and payload. A missing or generic type is read from the content, so a file is
// never described as something it is not. Parameters: part carries file_data and
// may declare mime_type and filename. Returns: the lowercase media type without
// parameters and the base64 payload, or a validation error.
func fileMediaType(part model.MessageContent) (mediaType, data string, err error) {
	data = part.FileData
	if len(data) >= len("data:") && strings.EqualFold(data[:len("data:")], "data:") {
		header, payload, found := strings.Cut(data[len("data:"):], ",")
		if !found {
			return "", "", errors.New("validation failed: file_data is not a valid data URL")
		}
		encoding := header[strings.LastIndexByte(header, ';')+1:]
		if !strings.EqualFold(strings.TrimSpace(encoding), "base64") {
			return "", "", errors.New("validation failed: a file_data URL must be base64 encoded")
		}
		mediaType, data = baseMediaType(header), payload
		if strings.EqualFold(mediaType, "base64") {
			mediaType = ""
		}
	}
	if genericMediaType(mediaType) {
		mediaType = baseMediaType(part.MIMEType)
	}
	if !genericMediaType(mediaType) {
		return mediaType, data, nil
	}
	if strings.EqualFold(path.Ext(part.Filename), ".pdf") {
		return claudePDFMediaType, data, nil
	}
	prefix := make([]byte, fileSniffBytes)
	read, err := io.ReadFull(base64.NewDecoder(base64.StdEncoding, strings.NewReader(data)), prefix)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) {
		return "", "", errors.Wrap(err, "validation failed: file_data is not valid base64")
	}
	return baseMediaType(http.DetectContentType(prefix[:read])), data, nil
}

// baseMediaType returns value without parameters, trimmed and in lower case.
func baseMediaType(value string) string {
	value, _, _ = strings.Cut(value, ";")
	return strings.ToLower(strings.TrimSpace(value))
}

// genericMediaType reports whether mediaType says nothing about the content.
func genericMediaType(mediaType string) bool {
	return mediaType == "" || mediaType == "application/octet-stream" || mediaType == "binary/octet-stream"
}

// isTextFile reports whether files of mediaType are plain text.
func isTextFile(mediaType string) bool {
	return strings.HasPrefix(mediaType, "text/") || textFileMediaTypes[mediaType] ||
		strings.HasSuffix(mediaType, "+json") || strings.HasSuffix(mediaType, "+xml") && !strings.HasPrefix(mediaType, "image/")
}

// fileLabel quotes a caller-supplied name or type for a refusal, shortened to a
// bounded length.
func fileLabel(value string) string {
	if value == "" {
		return "without a name"
	}
	runes := []rune(value)
	return strconv.Quote(strings.ToValidUTF8(string(runes[:min(len(runes), maxQuotedFileLabel)]), ""))
}
