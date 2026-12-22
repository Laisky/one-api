package anthropic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/channeltype"
	"github.com/Laisky/one-api/relay/model"
)

// TestFileContentMapsEveryReadableFile proves the block sent for each file type
// Claude documents, whether the type is declared, generic or missing.
func TestFileContentMapsEveryReadableFile(t *testing.T) {
	t.Parallel()
	encode := func(text string) string { return base64.StdEncoding.EncodeToString([]byte(text)) }
	pdf, note := encode("%PDF-1.7 body"), encode("héllo,<1>\n")
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="
	const text = `"source":{"type":"text","media_type":"text/plain","data":"héllo,<1>\n"}`
	pdfSource := `"source":{"type":"base64","media_type":"application/pdf","data":"` + pdf + `"}`
	pngBlock := `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + png + `"}}`
	for name, tc := range map[string]struct {
		part model.MessageContent
		want string
	}{
		"pdf_data_url":     {model.MessageContent{FileData: "data:application/pdf;base64," + pdf, Filename: "r.pdf"}, `{"type":"document","title":"r.pdf",` + pdfSource + `}`},
		"pdf_unnamed":      {model.MessageContent{FileData: "data:application/pdf;base64," + pdf}, `{"type":"document",` + pdfSource + `}`},
		"pdf_folded_type":  {model.MessageContent{FileData: "DATA:Application/PDF;name=r.pdf;BASE64," + pdf}, `{"type":"document",` + pdfSource + `}`},
		"pdf_bare":         {model.MessageContent{FileData: pdf}, `{"type":"document",` + pdfSource + `}`},
		"pdf_mime_member":  {model.MessageContent{FileData: pdf, MIMEType: "application/pdf"}, `{"type":"document",` + pdfSource + `}`},
		"pdf_by_extension": {model.MessageContent{FileData: "data:application/octet-stream;base64," + pdf, Filename: "R.PDF"}, `{"type":"document","title":"R.PDF",` + pdfSource + `}`},
		"text_plain":       {model.MessageContent{FileData: "data:text/plain;base64," + note, Filename: "n.txt"}, `{"type":"document","title":"n.txt",` + text + `}`},
		"text_markdown":    {model.MessageContent{FileData: "data:text/markdown;charset=utf-8;base64," + note}, `{"type":"document",` + text + `}`},
		"json":             {model.MessageContent{FileData: "data:application/json;base64," + note}, `{"type":"document",` + text + `}`},
		"json_suffix":      {model.MessageContent{FileData: "data:application/ld+json;base64," + note}, `{"type":"document",` + text + `}`},
		"text_bare":        {model.MessageContent{FileData: note, Filename: "main.go"}, `{"type":"document","title":"main.go",` + text + `}`},
		"text_no_type":     {model.MessageContent{FileData: "data:;base64," + note}, `{"type":"document",` + text + `}`},
		"text_only_base64": {model.MessageContent{FileData: "data:base64," + note}, `{"type":"document",` + text + `}`},
		"png":              {model.MessageContent{FileData: "data:image/png;base64," + png, Filename: "p.png"}, pngBlock},
		"png_bare":         {model.MessageContent{FileData: png}, pngBlock},
		"jpg_alias":        {model.MessageContent{FileData: "data:image/jpg;base64," + png}, strings.Replace(pngBlock, "image/png", "image/jpeg", 1)},
		"url":              {model.MessageContent{FileURL: "https://a.invalid/r?id=1", Filename: "r.pdf"}, `{"type":"document","title":"r.pdf","source":{"type":"url","url":"https://a.invalid/r?id=1"}}`},
		"url_declared":     {model.MessageContent{FileURL: "https://a.invalid/r", MIMEType: "application/pdf"}, `{"type":"document","source":{"type":"url","url":"https://a.invalid/r"}}`},
	} {
		budget := newRequestMediaBudget(context.Background(), maxRequestMediaBytes)
		budget.urlDocuments = true
		block, err := fileContent(budget, tc.part)
		require.NoError(t, err, name)
		encoded, err := json.Marshal(block)
		require.NoError(t, err, name)
		require.JSONEq(t, tc.want, string(encoded), name)
	}

	long, err := fileContent(nil, model.MessageContent{FileData: note, Filename: strings.Repeat("é", 600)})
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("é", 500), long.Title)
}

// TestFileContentRefusesUnreadableFiles proves every other file is a 400 that
// names the reason and never quotes the file.
func TestFileContentRefusesUnreadableFiles(t *testing.T) {
	t.Parallel()
	zip := base64.StdEncoding.EncodeToString([]byte("PK\x03\x04SECRETSECRET"))
	for name, tc := range map[string]struct {
		part model.MessageContent
		want string
	}{
		"file_id":        {model.MessageContent{FileID: "file-1"}, "file_id refers to a file stored at OpenAI"},
		"nothing":        {model.MessageContent{}, "requires file_data"},
		"docx":           {model.MessageContent{FileData: zip, Filename: "a.docx"}, `file "a.docx" has type "application/zip"`},
		"audio":          {model.MessageContent{FileData: "data:audio/wav;base64," + zip}, `file without a name has type "audio/wav"`},
		"svg":            {model.MessageContent{FileData: "data:image/svg+xml;base64," + zip}, "image/svg+xml"},
		"percent_url":    {model.MessageContent{FileData: "data:text/plain,SECRET"}, "must be base64 encoded"},
		"no_comma":       {model.MessageContent{FileData: "data:text/plain;base64"}, "not a valid data URL"},
		"pdf_not_base64": {model.MessageContent{FileData: "data:application/pdf;base64,%SECRET%"}, "not valid base64"},
		"pdf_empty":      {model.MessageContent{FileData: "data:application/pdf;base64,"}, "file_data is empty"},
		"text_base64":    {model.MessageContent{FileData: "data:text/plain;base64,%SECRET%"}, "not valid base64"},
		"text_blank":     {model.MessageContent{FileData: "data:text/plain;base64,ICAK"}, "file_data is empty"},
		"text_latin1":    {model.MessageContent{FileData: "data:text/plain;base64,4eE=", Filename: "a.txt"}, `text file "a.txt" is not UTF-8`},
		"quoted_name":    {model.MessageContent{FileData: "data:text/plain;base64,4eE=", Filename: "a\"b\n.txt"}, `text file "a\"b\n.txt" is not UTF-8`},
		"bare_garbage":   {model.MessageContent{FileData: "%SECRET%"}, "not valid base64"},
		"relative_url":   {model.MessageContent{FileURL: "/r.pdf"}, "absolute http or https URL"},
		"file_scheme":    {model.MessageContent{FileURL: "file:///etc/passwd"}, "absolute http or https URL"},
		"url_docx":       {model.MessageContent{FileURL: "https://a.invalid/r", MIMEType: "application/msword"}, "only PDF files by URL"},
	} {
		budget := newRequestMediaBudget(context.Background(), maxRequestMediaBytes)
		budget.urlDocuments = true
		_, err := fileContent(budget, tc.part)
		require.ErrorContains(t, err, tc.want, name)
		require.ErrorContains(t, err, "validation failed", name)
		require.NotContains(t, err.Error(), "SECRET", name)
	}
}

// TestFileBlockFollowsThePlatform proves which platforms get a document URL.
func TestFileBlockFollowsThePlatform(t *testing.T) {
	t.Parallel()
	part := model.MessageContent{Type: model.ContentTypeFile, FileURL: "https://a.invalid/r.pdf"}
	for channel, reads := range map[int]bool{channeltype.Anthropic: true, channeltype.Azure: true, channeltype.AwsClaude: false, channeltype.VertextAI: false} {
		_, err := FileBlock(processingContext(t, channel, `{}`), part)
		if reads {
			require.NoError(t, err, "channel type %d", channel)
			continue
		}
		require.ErrorContains(t, err, "file_data", "channel type %d", channel)
	}
	_, err := fileContent(nil, part)
	require.ErrorContains(t, err, "file_data")
}
