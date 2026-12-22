package controller

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
)

// claudeFilePDF is a two-page PDF skeleton whose page objects admission counts.
var claudeFilePDF = base64.StdEncoding.EncodeToString([]byte("%PDF-1.4\n1 0 obj<</Type/Page>>endobj\n2 0 obj<</Type/Page>>endobj\n%%EOF\n"))

// claudeFilePNG is a 1x1 PNG image.
const claudeFilePNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII="

// claudeFilePlatforms lists every hosting platform of Claude models.
var claudeFilePlatforms = []claudeWirePlatform{claudeWireFirstParty, claudeWireFoundry, claudeWireBedrock, claudeWireVertexGlobal}

// claudePartsFormat returns format with one user message made of parts, which are
// written in the format's own content schema.
func claudePartsFormat(format claudeWireFormat, parts string) claudeWireFormat {
	switch format.name {
	case "responses":
		format.body = `{"model":"alias","max_output_tokens":2000,"input":[{"role":"user","content":[` + parts + `]}]`
	default:
		format.body = `{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":[` + parts + `]}]`
	}
	return format
}

// claudeSentContent returns the content of message index of a provider request.
func claudeSentContent(t *testing.T, body []byte, index int) string {
	t.Helper()
	var sent struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	require.NoError(t, json.Unmarshal(body, &sent), "%s", body)
	require.Greater(t, len(sent.Messages), index)
	return string(sent.Messages[index].Content)
}

// TestClaudeFilesAreSentAndReservedAlikeOnEveryFormat proves that a file reaches
// every Claude platform as the block the Messages API documents, whichever client
// format carried it, and that each format reserves the same allowance for it
// before the provider call.
func TestClaudeFilesAreSentAndReservedAlikeOnEveryFormat(t *testing.T) {
	const text = "name,total\nA,<1>\n"
	encoded := base64.StdEncoding.EncodeToString([]byte(text))
	const picture = `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + claudeFilePNG + `"}}`
	plain, err := json.Marshal(text)
	require.NoError(t, err)
	for _, tc := range []struct {
		name string
		// block is the native block, and file the members of a Chat file object
		// and a Responses input_file part.
		block, file string
		// tokens is the least prompt allowance the file must reserve.
		tokens int
	}{
		{"pdf", `{"type":"document","title":"r.pdf","source":{"type":"base64","media_type":"application/pdf","data":"` + claudeFilePDF + `"}}`,
			`"filename":"r.pdf","file_data":"data:application/pdf;base64,` + claudeFilePDF + `"`, 2 * config.ClaudeNativePDFTokensPerPage},
		{"csv", `{"type":"document","title":"t.csv","source":{"type":"text","media_type":"text/plain","data":` + string(plain) + `}}`,
			`"filename":"t.csv","file_data":"data:text/csv;charset=utf-8;base64,` + encoded + `"`, 5},
		{"image", `{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + claudeFilePNG + `"}}`,
			`"filename":"p.png","file_data":"data:image/png;base64,` + claudeFilePNG + `"`, 4784},
	} {
		for _, platform := range claudeFilePlatforms {
			for _, stream := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%s/stream=%t", tc.name, platform.name, stream), func(t *testing.T) {
					var reserved []int64
					for _, format := range claudeWireFormats {
						// An image in both requests keeps the message structured on every
						// format, so the file is the only difference.
						question := `{"type":"text","text":"read"},` + picture
						part := tc.block
						switch format.name {
						case "chat":
							question = `{"type":"text","text":"read"},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + claudeFilePNG + `"}}`
							part = `{"type":"file","file":{` + tc.file + `}}`
						case "responses":
							question = `{"type":"input_text","text":"read"},{"type":"input_image","image_url":"data:image/png;base64,` + claudeFilePNG + `"}`
							part = `{"type":"input_file",` + tc.file + `}`
						}
						run := func(parts string) claudeWireResult {
							result := runClaudeWire(t, claudeWireCase{platform: platform, format: claudePartsFormat(format, parts),
								stream: stream, model: "claude-opus-5-6", usage: claudeWireUsage("")})
							require.Nil(t, result.apiErr, "%s: %v", format.name, result.apiErr)
							require.EqualValues(t, 1, result.calls)
							require.InDelta(t, claudeWireOpus55Quota, result.charged, 1)
							return result
						}
						without := run(question)
						with := run(question + "," + part)
						require.JSONEq(t, `[{"type":"text","text":"read"},`+picture+`,`+tc.block+`]`,
							claudeSentContent(t, with.body, 0), format.name)
						// One prompt token of Claude Opus 5.6 costs two quota.
						require.GreaterOrEqual(t, with.held-without.held, int64(2*tc.tokens), format.name)
						reserved = append(reserved, with.held-without.held)
					}
					require.Equal(t, reserved[0], reserved[1], "chat reserves the allowance of messages")
					require.Equal(t, reserved[0], reserved[2], "responses reserves the allowance of messages")
				})
			}
		}
	}
}

// TestClaudeFileURLsReachOnlyPlatformsThatReadThem proves a file URL is passed to
// Claude, never fetched by the gateway, where the platform reads PDFs by URL, and
// is a 400 without a provider call elsewhere.
func TestClaudeFileURLsReachOnlyPlatformsThatReadThem(t *testing.T) {
	const url = "https://files.example.invalid/r.pdf"
	for _, platform := range claudeFilePlatforms {
		for _, format := range claudeWireFormats[1:] {
			t.Run(platform.name+"/"+format.name, func(t *testing.T) {
				part := `{"type":"file","file":{"file_url":"` + url + `"}}`
				if format.name == "responses" {
					part = `{"type":"input_file","file_url":"` + url + `"}`
				}
				result := runClaudeWire(t, claudeWireCase{platform: platform, format: claudePartsFormat(format, part),
					model: "claude-opus-5-6", usage: claudeWireUsage("")})
				if platform.name == "bedrock" || platform.name == "vertex_global" {
					require.NotNil(t, result.apiErr)
					require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode)
					require.ErrorContains(t, result.apiErr.RawError, "file_data")
					require.Zero(t, result.calls)
					require.Zero(t, result.charged)
					return
				}
				require.Nil(t, result.apiErr, "%v", result.apiErr)
				require.JSONEq(t, `[{"type":"document","source":{"type":"url","url":"`+url+`"}}]`, claudeSentContent(t, result.body, 0))
				require.GreaterOrEqual(t, result.held, int64(2*config.ClaudeNativeDocumentTokenAllowance))
			})
		}
	}
}

// TestClaudeUnreadableContentIsRefusedBeforeDispatch proves content that Claude
// cannot take is a 400 that names the reason, without a provider call and without
// a charge, instead of an answer to a request that lost a part.
func TestClaudeUnreadableContentIsRefusedBeforeDispatch(t *testing.T) {
	docx := base64.StdEncoding.EncodeToString([]byte("PK\x03\x04 document"))
	for _, tc := range []struct{ name, chat, responses, want string }{
		{"file_id", `{"type":"file","file":{"file_id":"file-abc"}}`, `{"type":"input_file","file_id":"file-abc"}`, "file_id"},
		{"image_file_id", "", `{"type":"input_image","file_id":"file-abc"}`, "file_id"},
		{"docx", `{"type":"file","file":{"filename":"a.docx","file_data":"data:application/vnd.openxmlformats-officedocument.wordprocessingml.document;base64,` + docx + `"}}`,
			`{"type":"input_file","filename":"a.docx","file_data":"data:application/vnd.openxmlformats-officedocument.wordprocessingml.document;base64,` + docx + `"}`, "wordprocessingml"},
		{"bare_docx", `{"type":"file","file":{"filename":"a.docx","file_data":"` + docx + `"}}`, `{"type":"input_file","filename":"a.docx","file_data":"` + docx + `"}`, "a.docx"},
		{"invalid_pdf", `{"type":"file","file":{"filename":"a.pdf","file_data":"data:application/pdf;base64,@@@"}}`, `{"type":"input_file","filename":"a.pdf","file_data":"data:application/pdf;base64,@@@"}`, "base64"},
		{"invalid_text", `{"type":"file","file":{"filename":"a.txt","file_data":"data:text/plain;base64,/w=="}}`, `{"type":"input_file","filename":"a.txt","file_data":"data:text/plain;base64,/w=="}`, "UTF-8"},
		{"no_source", `{"type":"file","file":{"filename":"a.pdf"}}`, `{"type":"input_file","filename":"a.pdf"}`, ""},
		{"audio", `{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}`, `{"type":"input_audio","input_audio":{"data":"AAAA","format":"wav"}}`, "input_audio"},
		{"video", `{"type":"video_url","video_url":{"url":"https://example.invalid/a.mp4"}}`, `{"type":"input_video","video_url":"https://example.invalid/a.mp4"}`, ""},
		{"unknown", `{"type":"hologram","hologram":{}}`, `{"type":"hologram","hologram":{}}`, ""},
	} {
		for _, format := range claudeWireFormats[1:] {
			part := tc.chat
			if format.name == "responses" {
				part = tc.responses
			}
			if part == "" {
				continue
			}
			for _, platform := range claudeFilePlatforms {
				t.Run(tc.name+"/"+format.name+"/"+platform.name, func(t *testing.T) {
					text := `{"type":"text","text":"read"},`
					if format.name == "responses" {
						text = `{"type":"input_text","text":"read"},`
					}
					result := runClaudeWire(t, claudeWireCase{platform: platform, format: claudePartsFormat(format, text+part),
						model: "claude-opus-5-6", usage: claudeWireUsage("")})
					require.NotNil(t, result.apiErr, "sent %s", result.body)
					require.Equal(t, http.StatusBadRequest, result.apiErr.StatusCode, "%v", result.apiErr)
					require.ErrorContains(t, result.apiErr.RawError, tc.want)
					require.NotContains(t, result.apiErr.Error.Message, docx, "a refusal must not quote the file")
					require.Zero(t, result.calls)
					require.Zero(t, result.charged)
				})
			}
		}
	}
}

// TestClaudeToolResultFilesReachClaude proves files and images inside a tool
// result reach Claude in that result and are reserved, on both converted formats.
func TestClaudeToolResultFilesReachClaude(t *testing.T) {
	file := `"filename":"r.pdf","file_data":"data:application/pdf;base64,` + claudeFilePDF + `"`
	chat := claudeWireFormats[1]
	chat.body = `{"model":"alias","max_tokens":2000,"messages":[{"role":"user","content":"go"},` +
		`{"role":"assistant","tool_calls":[{"id":"toolu_1","type":"function","function":{"name":"fetch","arguments":"{}"}}]},` +
		`{"role":"tool","tool_call_id":"toolu_1","content":[{"type":"text","text":"found"},{"type":"file","file":{` + file + `}},{"type":"image_url","image_url":{"url":"data:image/png;base64,` + claudeFilePNG + `"}}]}]`
	responses := claudeWireFormats[2]
	responses.body = `{"model":"alias","max_output_tokens":2000,"input":[{"role":"user","content":"go"},` +
		`{"type":"function_call","call_id":"toolu_1","name":"fetch","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"toolu_1","output":[{"type":"input_text","text":"found"},{"type":"input_file",` + file + `},{"type":"input_image","image_url":"data:image/png;base64,` + claudeFilePNG + `"}]}]`
	for _, format := range []claudeWireFormat{chat, responses} {
		for _, platform := range claudeFilePlatforms {
			t.Run(format.name+"/"+platform.name, func(t *testing.T) {
				result := runClaudeWire(t, claudeWireCase{platform: platform, format: format, model: "claude-opus-5-6", usage: claudeWireUsage("")})
				require.Nil(t, result.apiErr, "%v", result.apiErr)
				require.JSONEq(t, `[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"found"},`+
					`{"type":"document","title":"r.pdf","source":{"type":"base64","media_type":"application/pdf","data":"`+claudeFilePDF+`"}},`+
					`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+claudeFilePNG+`"}}]}]`, claudeSentContent(t, result.body, 2))
				require.GreaterOrEqual(t, result.held, int64(2*(2*config.ClaudeNativePDFTokensPerPage+4784)+20_000))
			})
		}
	}
}

// TestClaudeToolResultFileReferenceIsNamedUnavailable proves that a stored file of
// another provider becomes one plain sentence, that the images beside it stay images
// instead of base64 text, and that the hold follows the request Claude receives.
func TestClaudeToolResultFileReferenceIsNamedUnavailable(t *testing.T) {
	format := claudeWireFormats[2]
	body := `{"model":"alias","max_output_tokens":2000,"input":[{"role":"user","content":"go"},` +
		`{"type":"function_call","call_id":"toolu_1","name":"fetch","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"toolu_1","output":[{"type":"input_text","text":"found"},%s{"type":"input_image","image_url":"data:image/png;base64,` + claudeFilePNG + `"}]}]`
	for _, platform := range claudeFilePlatforms {
		t.Run(platform.name, func(t *testing.T) {
			run := func(part string) claudeWireResult {
				format.body = fmt.Sprintf(body, part)
				result := runClaudeWire(t, claudeWireCase{platform: platform, format: format, model: "claude-opus-5-6", usage: claudeWireUsage("")})
				require.Nil(t, result.apiErr, "%v", result.apiErr)
				return result
			}
			result := run(`{"type":"input_image","file_id":"file-abc"},{"type":"input_file","file_id":"file-def","cache_control":{"type":"ephemeral"}},`)
			require.JSONEq(t, `[{"type":"tool_result","tool_use_id":"toolu_1","cache_control":{"type":"ephemeral"},"content":[{"type":"text","text":"found"},`+
				`{"type":"text","text":"The file \"file-abc\" is not available on this provider."},{"type":"text","text":"The file \"file-def\" is not available on this provider."},`+
				`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+claudeFilePNG+`"}}]}]`, claudeSentContent(t, result.body, 2))
			require.Greater(t, result.held, run("").held)
			require.InDelta(t, claudeWireOpus55Quota, result.charged, 1)
		})
	}
}

// TestClaudeCacheControlsAreSentAndReservedAtTheirWriteRate proves that cache
// controls reach Claude from every client format, that the hold prices the prompt
// at the costliest cache write they permit, and that a request without controls
// reserves what it did before.
func TestClaudeCacheControlsAreSentAndReservedAtTheirWriteRate(t *testing.T) {
	long := strings.Repeat("cache this reference text ", 400)
	for _, platform := range claudeFilePlatforms {
		for _, format := range claudeWireFormats {
			t.Run(platform.name+"/"+format.name, func(t *testing.T) {
				kind := "text"
				if format.name == "responses" {
					kind = "input_text"
				}
				run := func(control, members string, stream bool) claudeWireResult {
					part := func(control string) string { return fmt.Sprintf(`{"type":%q,"text":%q%s}`, kind, long, control) }
					result := runClaudeWire(t, claudeWireCase{platform: platform, format: claudePartsFormat(format, part(control)+","+part("")),
						stream: stream, model: "claude-opus-5-6", members: members, usage: claudeWireUsage("")})
					require.Nil(t, result.apiErr, "%v", result.apiErr)
					return result
				}
				plain := run("", "", false)
				require.NotContains(t, string(plain.body), "cache_control")
				// Everything but the 2,000 output tokens at USD 20 is the prompt, with
				// the buffer that only the Chat and Responses quotes add.
				prompt := plain.held - 20_000
				if format.name != "messages" {
					prompt -= 2 * config.PreConsumedQuota
				}
				require.Greater(t, prompt, int64(3_000))
				for _, tc := range []struct {
					name, control string
					factor        float64
				}{
					{"default_ttl", `,"cache_control":{"type":"ephemeral"}`, 1.25},
					{"5m", `,"cache_control":{"type":"ephemeral","ttl":"5m"}`, 1.25},
					{"1h", `,"cache_control":{"type":"ephemeral","ttl":"1h"}`, 2},
				} {
					for _, stream := range []bool{false, true} {
						result := run(tc.control, "", stream)
						require.InDelta(t, float64(prompt)*tc.factor, float64(prompt+result.held-plain.held), 4, tc.name)
						sent := claudeSentContent(t, result.body, 0)
						require.JSONEq(t, fmt.Sprintf(`[{"type":"text","text":%q%s},{"type":"text","text":%q}]`, long, tc.control, long), sent, tc.name)
					}
				}
				automatic := run("", `,"cache_control":{"type":"ephemeral","ttl":"1h"}`, false)
				require.InDelta(t, float64(prompt)*2, float64(prompt+automatic.held-plain.held), 4)
				if platform.name == "bedrock" && format.name != "messages" {
					// Bedrock refuses the root field, so the breakpoint that automatic
					// caching sets on the last block is sent explicitly.
					require.Equal(t, 1, strings.Count(string(automatic.body), `"cache_control"`))
					require.True(t, strings.HasSuffix(claudeSentContent(t, automatic.body, 0), `"cache_control":{"type":"ephemeral","ttl":"1h"}}]`), "%s", automatic.body)
					return
				}
				var root struct {
					CacheControl json.RawMessage `json:"cache_control"`
				}
				require.NoError(t, json.Unmarshal(automatic.body, &root))
				require.JSONEq(t, `{"type":"ephemeral","ttl":"1h"}`, string(root.CacheControl))
			})
		}
	}
}
