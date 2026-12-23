package gemini

import (
	"cmp"
	"encoding/base64"
	stderrors "errors"
	"io"
	"mime"
	"net"
	"net/url"
	"path"
	"strings"

	"github.com/Laisky/errors/v2"
)

// Native media source validation errors. Messages are client-facing and never
// include URLs, filenames, or payloads.
var (
	errMediaSourceCount                = stderrors.New("media requires exactly one source")
	errMediaDataURINotBase64           = stderrors.New("media data URI must contain base64 data")
	errMediaDataURIMIMEInvalid         = stderrors.New("media data URI requires a valid MIME type")
	errMediaMIMEConflict               = stderrors.New("media MIME type conflicts with data URI")
	errMediaMIMEUnsupported            = stderrors.New("unsupported or mismatched media MIME type")
	errInlineMediaTooLargeUseReference = stderrors.New("inline media exceeds the relay limit; use a public HTTPS reference")
	errMediaDataInvalidBase64          = stderrors.New("media data must be non-empty valid base64")
	errInlineMediaTooLarge             = stderrors.New("inline media exceeds the relay limit")
	errMediaMIMEInvalid                = stderrors.New("media MIME type is invalid")
	errMediaReferenceNotPublicHTTPS    = stderrors.New("media reference must be a public HTTPS URL without user credentials or fragments")
	errMediaReferencePort              = stderrors.New("media reference must use HTTPS port 443")
	errMediaReferencePrivate           = stderrors.New("private media references are not supported")
	errMediaReferenceProviderFile      = stderrors.New("private provider file references require owner-scoped resolution")
)

// This is a relay memory bound, not Google's model size limit. Larger inputs
// must use public HTTPS references; this converter never downloads remote media.
const nativeInlineMediaLimit int64 = 100_000_000

// nativeMediaSource is a normalized source envelope, not a fetch instruction.
type nativeMediaSource struct {
	URI      string
	Data     string
	MIMEType string
	Filename string
	Kind     string
}

// prepareNativeMediaSource converts one media source to inlineData or fileData.
// It returns the normalized modality and decoded byte count for admission.
// Errors deliberately omit URLs, filenames and payloads. Private provider file
// IDs and gs:// references require a separate, owner-scoped file resolver and
// are not accepted by this public-reference path.
func prepareNativeMediaSource(source nativeMediaSource) (Part, string, int64, error) {
	if (source.URI == "") == (source.Data == "") {
		return Part{}, "", 0, errors.WithStack(errMediaSourceCount)
	}
	mediaType, err := source.expandDataURI()
	if err != nil {
		return Part{}, "", 0, err
	}
	if mediaType == "" {
		mediaType = nativeMIMEFromFilename(source.name())
	}
	kind := nativeMIMEKind(mediaType)
	if kind == "" || (source.Kind != "" && source.Kind != kind) {
		return Part{}, "", 0, errors.WithStack(errMediaMIMEUnsupported)
	}
	if source.URI != "" {
		if err := validatePublicMediaURI(source.URI); err != nil {
			return Part{}, "", 0, err
		}
		return Part{FileData: &FileData{MimeType: mediaType, FileURI: source.URI}}, kind, 0, nil
	}
	size, err := inlineMediaSize(mediaType, source.Data)
	if err != nil {
		return Part{}, "", 0, err
	}
	return Part{InlineData: &InlineData{MimeType: mediaType, Data: source.Data}}, kind, size, nil
}

// expandDataURI replaces a data URI, which either field may hold, by its base64
// payload. It returns the normalized MIME type that the caller or the data URI
// declares, empty when neither does, or an error when the two disagree.
func (s *nativeMediaSource) expandDataURI() (string, error) {
	mediaType, err := normalizeNativeMIME(s.MIMEType)
	if err != nil {
		return "", err
	}
	encoded, ok := strings.CutPrefix(cmp.Or(s.URI, s.Data), "data:")
	if !ok {
		return mediaType, nil
	}
	header, payload, hasPayload := strings.Cut(encoded, ",")
	declared, isBase64 := strings.CutSuffix(header, ";base64")
	if !hasPayload || !isBase64 {
		return "", errors.WithStack(errMediaDataURINotBase64)
	}
	declaredType, err := normalizeNativeMIME(declared)
	if err != nil || declaredType == "" {
		return "", errors.WithStack(errMediaDataURIMIMEInvalid)
	}
	if mediaType != "" && mediaType != declaredType {
		return "", errors.WithStack(errMediaMIMEConflict)
	}
	s.URI, s.Data = "", payload
	return declaredType, nil
}

// name returns the filename that may tell the MIME type: the declared one, or
// the path of a reference.
func (s nativeMediaSource) name() string {
	if s.Filename == "" && s.URI != "" {
		if u, err := url.Parse(s.URI); err == nil {
			return u.Path
		}
	}
	return s.Filename
}

// inlineMediaSize validates a base64 payload without keeping its bytes.
// Parameters: mediaType selects the limit, and data is the payload. Returns the
// decoded byte count, or an error for an invalid, empty or oversized payload.
func inlineMediaSize(mediaType, data string) (int64, error) {
	limit := nativeInlineMediaLimit
	if mediaType == "application/pdf" {
		limit = 50_000_000
	}
	if int64(len(data)) > (limit+2)/3*4 {
		return 0, errors.WithStack(errInlineMediaTooLargeUseReference)
	}
	decoder := base64.NewDecoder(base64.StdEncoding.Strict(), strings.NewReader(data))
	n, err := io.Copy(io.Discard, io.LimitReader(decoder, limit+1))
	if err != nil || n == 0 {
		return 0, errors.WithStack(errMediaDataInvalidBase64)
	}
	if n > limit {
		return 0, errors.WithStack(errInlineMediaTooLarge)
	}
	return n, nil
}

// normalizeNativeMIME normalizes an explicit type without accepting parameters.
func normalizeNativeMIME(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	typ, params, err := mime.ParseMediaType(raw)
	if err != nil || len(params) != 0 {
		return "", errors.WithStack(errMediaMIMEInvalid)
	}
	switch typ {
	case "audio/mp3":
		return "audio/mpeg", nil
	case "audio/x-wav":
		return "audio/wav", nil
	}
	return typ, nil
}

// nativeMIMEKind defines containers accepted by the native media bridge.
func nativeMIMEKind(typ string) string {
	switch typ {
	case "video/mp4", "video/mpeg", "video/quicktime", "video/x-msvideo", "video/x-flv", "video/webm", "video/x-ms-wmv", "video/3gpp":
		return "video"
	case "audio/wav", "audio/mpeg", "audio/mp4", "audio/aac", "audio/flac", "audio/ogg", "audio/webm", "audio/aiff", "audio/x-aiff":
		return "audio"
	case "application/pdf":
		return "file"
	case "image/jpeg", "image/png", "image/webp", "image/heic", "image/heif":
		return "image"
	default:
		return ""
	}
}

// nativeMIMEByExtension is a deterministic allowlist, not an OS MIME registry.
var nativeMIMEByExtension = map[string]string{
	".mp4":  "video/mp4",
	".mpeg": "video/mpeg",
	".mpg":  "video/mpeg",
	".mov":  "video/quicktime",
	".avi":  "video/x-msvideo",
	".flv":  "video/x-flv",
	".webm": "video/webm",
	".wmv":  "video/x-ms-wmv",
	".3gp":  "video/3gpp",
	".pdf":  "application/pdf",
	".wav":  "audio/wav",
	".mp3":  "audio/mpeg",
	".m4a":  "audio/mp4",
	".aac":  "audio/aac",
	".flac": "audio/flac",
	".ogg":  "audio/ogg",
	".aif":  "audio/aiff",
	".aiff": "audio/aiff",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".webp": "image/webp",
	".heic": "image/heic",
	".heif": "image/heif",
}

// nativeMIMEFromFilename returns the allowlisted MIME type of a filename or URL
// path, or an empty string for an unknown extension.
func nativeMIMEFromFilename(name string) string {
	return nativeMIMEByExtension[strings.ToLower(path.Ext(name))]
}

// validatePublicMediaURI accepts only credential-free public HTTPS references.
// The upstream provider, not the gateway, retrieves them. Provider-owned Files
// API references are excluded: possession of a channel credential is not proof
// that a caller owns a private file stored under that upstream account.
func validatePublicMediaURI(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Fragment != "" || u.Opaque != "" {
		return errors.WithStack(errMediaReferenceNotPublicHTTPS)
	}
	if port := u.Port(); port != "" && port != "443" {
		return errors.WithStack(errMediaReferencePort)
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || (net.ParseIP(host) == nil && !strings.Contains(host, ".")) {
		return errors.WithStack(errMediaReferencePrivate)
	}
	if ip := net.ParseIP(host); ip != nil && (!ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()) {
		return errors.WithStack(errMediaReferencePrivate)
	}
	if IsGoogleGenerativeAPIHost(host) {
		return errors.WithStack(errMediaReferenceProviderFile)
	}
	return nil
}
