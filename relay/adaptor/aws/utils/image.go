package utils

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"

	"github.com/Laisky/one-api/common/client"
	"github.com/Laisky/one-api/common/config"
	"github.com/Laisky/one-api/common/image"
	netutil "github.com/Laisky/one-api/common/network"
)

// DownloadImageFromURL downloads an image from a URL and returns the image data and format
// Supports both HTTP/HTTPS URLs and data URIs with base64-encoded images
func DownloadImageFromURL(ctx context.Context, imageURL string) ([]byte, types.ImageFormat, error) {
	// Validate URL
	if imageURL == "" {
		return nil, "", errors.New("image URL is empty")
	}

	// Check if this is a data URI (base64-encoded image)
	if strings.HasPrefix(imageURL, "data:") {
		return handleDataURI(imageURL)
	}

	// Handle HTTP/HTTPS URLs (existing logic)
	return downloadImageFromHTTPURL(ctx, imageURL)
}

// handleDataURI processes data URI with base64-encoded image data
// Format: data:image/[format];base64,[base64-encoded-data]
func handleDataURI(dataURI string) ([]byte, types.ImageFormat, error) {
	// Parse data URI format: data:image/format;base64,data
	if !strings.HasPrefix(dataURI, "data:") {
		return nil, "", errors.New("invalid data URI: must start with 'data:'")
	}

	// Find the comma that separates metadata from data
	commaIndex := strings.Index(dataURI, ",")
	if commaIndex == -1 {
		return nil, "", errors.New("invalid data URI: missing comma separator")
	}

	// Extract metadata and data parts
	metadata := dataURI[5:commaIndex] // Skip "data:" prefix
	encodedData := dataURI[commaIndex+1:]

	// Parse metadata: image/format;base64
	if !strings.Contains(metadata, "image/") {
		return nil, "", errors.New("invalid data URI: not an image type")
	}
	if !strings.Contains(metadata, "base64") {
		return nil, "", errors.New("invalid data URI: only base64 encoding supported")
	}

	// Extract image format from metadata
	format, err := detectImageFormatFromDataURI(metadata)
	if err != nil {
		return nil, "", errors.Wrap(err, "failed to detect image format from data URI")
	}

	if err := image.ValidateInlineImageBase64Size(encodedData); err != nil {
		return nil, "", errors.Wrap(err, "inline image exceeds size limit")
	}

	// Decode base64 data
	imageData, err := base64.StdEncoding.DecodeString(encodedData)
	if err != nil {
		return nil, "", errors.Wrap(err, "failed to decode base64 image data")
	}

	// Verify we have actual image data
	if len(imageData) == 0 {
		return nil, "", errors.New("decoded image data is empty")
	}

	// Check size limit using configurable MaxInlineImageSizeMB
	maxSizeBytes := image.MaxInlineImageBytes()
	if int64(len(imageData)) > maxSizeBytes {
		return nil, "", errors.Errorf("decoded image data too large: %d bytes (max: %dMB)", len(imageData), config.MaxInlineImageSizeMB)
	}

	// Additional validation: check magic bytes to confirm format
	actualFormat, err := detectImageFormatFromBytes(imageData)
	if err != nil {
		// If we can't detect from bytes, use the format from data URI
		return imageData, format, nil
	}

	// Use the more accurate format detection from bytes if available
	return imageData, actualFormat, nil
}

// downloadImageFromHTTPURL downloads an image from an HTTP/HTTPS URL (original logic)
func downloadImageFromHTTPURL(ctx context.Context, imageURL string) ([]byte, types.ImageFormat, error) {
	// Reject private or local addresses to prevent SSRF.
	if _, err := netutil.ValidateExternalURL(ctx, imageURL); err != nil {
		return nil, "", errors.Wrap(err, "image URL is not allowed")
	}

	// Create request with context
	req, err := http.NewRequestWithContext(ctx, "GET", imageURL, nil)
	if err != nil {
		return nil, "", errors.Wrap(err, "failed to create HTTP request")
	}

	// Set user agent to avoid blocking
	req.Header.Set("User-Agent", "OneAPI-AWS-Image-Downloader/1.0")

	// Make the request
	resp, err := client.UserContentRequestHTTPClient.Do(req)
	if err != nil {
		return nil, "", errors.Wrap(err, "failed to download image")
	}
	defer resp.Body.Close()

	// Check HTTP status
	if resp.StatusCode != http.StatusOK {
		return nil, "", errors.Errorf("HTTP error: %d %s", resp.StatusCode, resp.Status)
	}

	// Check content type
	contentType := resp.Header.Get("Content-Type")
	format, err := detectImageFormat(contentType, imageURL)
	if err != nil {
		return nil, "", errors.Wrap(err, "detect image format")
	}

	// Read image data with size limit using configurable MaxInlineImageSizeMB
	maxSizeBytes := image.MaxInlineImageBytes()
	imageData, err := io.ReadAll(io.LimitReader(resp.Body, maxSizeBytes+1))
	if err != nil {
		return nil, "", errors.Wrap(err, "failed to read image data")
	}
	if int64(len(imageData)) > maxSizeBytes {
		return nil, "", errors.Errorf("downloaded image data too large: %d bytes (max: %dMB)", len(imageData), config.MaxInlineImageSizeMB)
	}

	// Verify we have actual image data
	if len(imageData) == 0 {
		return nil, "", errors.New("downloaded image is empty")
	}

	// Additional validation: check magic bytes to confirm format
	actualFormat, err := detectImageFormatFromBytes(imageData)
	if err != nil {
		// If we can't detect from bytes, use the content-type/URL detection
		return imageData, format, nil
	}

	// Use the more accurate format detection from bytes if available
	return imageData, actualFormat, nil
}

// detectImageFormatFromDataURI detects image format from data URI metadata
// Format: image/format;base64 -> types.ImageFormat
func detectImageFormatFromDataURI(metadata string) (types.ImageFormat, error) {
	// Convert to lowercase for case-insensitive matching
	lowerMetadata := strings.ToLower(metadata)

	switch {
	case strings.Contains(lowerMetadata, "image/png"):
		return types.ImageFormatPng, nil
	case strings.Contains(lowerMetadata, "image/jpeg"), strings.Contains(lowerMetadata, "image/jpg"):
		return types.ImageFormatJpeg, nil
	case strings.Contains(lowerMetadata, "image/gif"):
		return types.ImageFormatGif, nil
	case strings.Contains(lowerMetadata, "image/webp"):
		return types.ImageFormatWebp, nil
	}

	// If we can't detect the format, return error
	return "", errors.Errorf("unsupported image format in data URI metadata: %s", metadata)
}

// detectImageFormat determines image format from content type and URL
func detectImageFormat(contentType, imageURL string) (types.ImageFormat, error) {
	// First try content type
	switch {
	case strings.Contains(contentType, "image/png"):
		return types.ImageFormatPng, nil
	case strings.Contains(contentType, "image/jpeg"), strings.Contains(contentType, "image/jpg"):
		return types.ImageFormatJpeg, nil
	case strings.Contains(contentType, "image/gif"):
		return types.ImageFormatGif, nil
	case strings.Contains(contentType, "image/webp"):
		return types.ImageFormatWebp, nil
	}

	// Fallback to URL extension
	lowerURL := strings.ToLower(imageURL)
	switch {
	case strings.HasSuffix(lowerURL, ".png"):
		return types.ImageFormatPng, nil
	case strings.HasSuffix(lowerURL, ".jpg"), strings.HasSuffix(lowerURL, ".jpeg"):
		return types.ImageFormatJpeg, nil
	case strings.HasSuffix(lowerURL, ".gif"):
		return types.ImageFormatGif, nil
	case strings.HasSuffix(lowerURL, ".webp"):
		return types.ImageFormatWebp, nil
	}

	// Default to PNG if unable to detect
	return types.ImageFormatPng, nil
}

// detectImageFormatFromBytes detects image format from magic bytes
// Uses proper magic byte validation for robust format detection
func detectImageFormatFromBytes(data []byte) (types.ImageFormat, error) {
	if len(data) < 8 {
		return "", errors.New("insufficient data to detect image format")
	}

	// Check magic bytes with proper validation
	switch {
	case len(data) >= 8 &&
		data[0] == 0x89 && data[1] == 0x50 && data[2] == 0x4E && data[3] == 0x47 &&
		data[4] == 0x0D && data[5] == 0x0A && data[6] == 0x1A && data[7] == 0x0A:
		// PNG: Complete 8-byte signature: 89 50 4E 47 0D 0A 1A 0A
		return types.ImageFormatPng, nil

	case len(data) >= 2 && data[0] == 0xFF && data[1] == 0xD8:
		// JPEG: Starts with FF D8, third byte can vary (E0, E1, DB, etc.)
		return types.ImageFormatJpeg, nil

	case len(data) >= 6 &&
		data[0] == 0x47 && data[1] == 0x49 && data[2] == 0x46 && data[3] == 0x38 &&
		(data[4] == 0x37 || data[4] == 0x39) && data[5] == 0x61:
		// GIF: GIF87a or GIF89a format validation
		return types.ImageFormatGif, nil

	case len(data) >= 12 &&
		data[0] == 0x52 && data[1] == 0x49 && data[2] == 0x46 && data[3] == 0x46 &&
		data[8] == 0x57 && data[9] == 0x45 && data[10] == 0x42 && data[11] == 0x50:
		// WebP: RIFF header (52 49 46 46) + WEBP signature at bytes 8-11
		return types.ImageFormatWebp, nil
	}

	return "", errors.New("unsupported image format")
}
