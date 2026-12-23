package gemini

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/relay/model"
)

// groundedCandidate decodes a candidate. Parameters: parts and grounding are JSON.
func groundedCandidate(t *testing.T, parts, grounding string) *ChatCandidate {
	t.Helper()
	var candidate ChatCandidate
	require.NoError(t, json.Unmarshal([]byte(`{"content":{"parts":[`+parts+`]},"groundingMetadata":`+grounding+`}`), &candidate))
	return &candidate
}

// TestGoogleCitationOffsets proves that a cited segment is found by its byte offsets in a
// part or in the whole answer, that its own text decides, that a wrong offset cannot cut a
// character or leave the text, and that a source without a segment is not lost.
func TestGoogleCitationOffsets(t *testing.T) {
	const chunks = `"groundingChunks":[{"web":{"uri":"u0","title":"t0"}},{"maps":{"uri":"u1","title":"t1"}},{"web":{"title":"no address"}}]`
	support := func(segment, indices string) string {
		return `{` + chunks + `,"groundingSupports":[{"segment":{` + segment + `},"groundingChunkIndices":[` + indices + `]}]}`
	}
	// The parts are "é東" (5 bytes, 2 characters) and "x🌦y" (6 bytes, 3 characters).
	parts := `{"text":"é東"},{"text":"x🌦y"}`
	end := []string{"5-5 u0", "5-5 u1"}
	for name, tc := range map[string]struct {
		grounding string
		want      []string
	}{
		"in_its_part":       {support(`"partIndex":1,"startIndex":1,"endIndex":5,"text":"🌦"`, "0"), []string{"3-4 u0", end[1]}},
		"in_whole_answer":   {support(`"startIndex":6,"endIndex":10,"text":"🌦"`, "0"), []string{"3-4 u0", end[1]}},
		"streamed_part":     {support(`"partIndex":1,"startIndex":6,"endIndex":10,"text":"🌦"`, "0"), []string{"3-4 u0", end[1]}},
		"wrong_offsets":     {support(`"startIndex":0,"endIndex":2,"text":"東"`, "1"), []string{"1-2 u1", end[0]}},
		"without_text":      {support(`"startIndex":2,"endIndex":5`, "0,1"), []string{"1-2 u0", "1-2 u1"}},
		"inside_characters": {support(`"startIndex":3,"endIndex":8`, "0"), []string{"1-4 u0", end[1]}},
		"repeated":          {support(`"startIndex":0,"endIndex":2,"text":"é"`, "0,0"), []string{"0-1 u0", end[1]}},
		"unknown_text":      {support(`"startIndex":0,"endIndex":2,"text":"missing"`, "0"), end},
		"outside":           {support(`"startIndex":2,"endIndex":400`, "0"), end},
		"overflow":          {support(`"partIndex":1,"startIndex":1,"endIndex":9223372036854775807`, "0"), end},
		"negative":          {support(`"partIndex":-1,"startIndex":-5,"endIndex":2`, "0,-1,99"), end},
		"no_address":        {support(`"startIndex":0,"endIndex":2`, "2"), end},
		"no_segments":       {`{` + chunks + `}`, end},
		"unreadable":        {`{"groundingChunks":"none","webSearchQueries":7}`, nil},
		"null":              {`null`, nil},
	} {
		t.Run(name, func(t *testing.T) {
			candidate := groundedCandidate(t, parts, tc.grounding)
			readGoogleAnswer(candidate)
			var got []string
			for _, annotation := range candidate.annotations {
				source := annotation.UrlCitation
				got = append(got, fmt.Sprintf("%d-%d %s", source.StartIndex, source.EndIndex, source.Url))
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// TestGoogleClaudeCitations proves that a Claude text is divided where its sources change,
// also where cited segments overlap or begin in another part, and that no character and no
// provider metadata is lost.
func TestGoogleClaudeCitations(t *testing.T) {
	for _, streamed := range []bool{false, true} {
		t.Run(fmt.Sprintf("streamed=%t", streamed), func(t *testing.T) { requireDividedClaudeText(t, streamed) })
	}
}

// requireDividedClaudeText checks the citations of one text. The parts of a stream are
// pieces of one text, those of a whole answer keep their borders.
func requireDividedClaudeText(t *testing.T, streamed bool) {
	t.Helper()
	const text = "ab東cd🌦ef"
	segment := func(start, end string, chunk int) string {
		from := strings.Index(text, start)
		return fmt.Sprintf(`{"segment":{"startIndex":%d,"endIndex":%d},"groundingChunkIndices":[%d]}`, from, strings.Index(text, end)+len(end), chunk)
	}
	candidate := groundedCandidate(t, `{"text":"ab東c"},{"text":"d🌦ef","thoughtSignature":"c2ln"}`,
		`{"groundingChunks":[{"web":{"uri":"u0"}},{"web":{"uri":"u1"}}],"groundingSupports":[`+segment("b", "d", 0)+`,`+segment("c", "🌦", 1)+`]}`)
	var answer googleAnswer
	answer.observe(candidate)
	blocks := answer.claudeContent([]model.ClaudeContent{{Type: "text", Text: "ab"}, {Type: "text", Text: "東c"},
		{Type: "text", Text: "d🌦ef", ExtraContent: model.GooglePartMetadata("c2ln", false)}}, streamed)
	var got []string
	for i, block := range blocks {
		var sources []claudeSource
		if block.Citations != nil {
			require.NoError(t, json.Unmarshal(block.Citations, &sources))
		}
		piece := block.Text
		for _, source := range sources {
			piece += " " + source.URL
		}
		got = append(got, piece)
		require.Equal(t, i == len(blocks)-1, block.ExtraContent != nil, "the signature stays at the end")
	}
	want := []string{"a", "b東 u0", "c u0 u1", "d u0 u1", "🌦 u1", "ef"}
	if streamed {
		want = []string{"a", "b東 u0", "cd u0 u1", "🌦 u1", "ef"}
	}
	require.Equal(t, want, got)
}

// TestGoogleCodeRuns proves that every run has its output and status, also a failed run, a
// run that was cut off and a result without code.
func TestGoogleCodeRuns(t *testing.T) {
	code := func(name string) string { return `{"executableCode":{"language":"PYTHON","code":"` + name + `"}}` }
	result := func(outcome, output string) string {
		return `{"codeExecutionResult":{"outcome":"` + outcome + `","output":"` + output + `"}}`
	}
	candidate := groundedCandidate(t, result("OUTCOME_OK", "stray")+","+code("a")+","+result("OUTCOME_OK", "1")+","+code("b")+","+result("OUTCOME_FAILED", "error")+","+code("c"), "null")
	var answer googleAnswer
	answer.observe(candidate)
	var blocks []model.ClaudeContent
	for _, part := range candidate.Content.Parts {
		blocks = answer.appendClaudeCode(blocks, part)
	}
	var got []string
	for _, block := range answer.claudeContent(blocks, false) {
		got = append(got, block.Type+string(block.Input)+string(block.Content))
	}
	result2 := func(out, err string, code int) string {
		return fmt.Sprintf(`code_execution_tool_result{"content":[],"return_code":%d,"stderr":%q,"stdout":%q,"type":"code_execution_result"}`, code, err, out)
	}
	require.Equal(t, []string{`server_tool_use{"code":"a"}`, result2("1", "", 0), `server_tool_use{"code":"b"}`, result2("", "error", 1), `server_tool_use{"code":"c"}`, result2("", "", 1)}, got)
}

// TestGoogleStreamSteps proves the order of a streamed answer: text, sources, signature,
// then searches with the finish reason, and that nothing is sent twice when an event
// follows the finish reason.
func TestGoogleStreamSteps(t *testing.T) {
	state := &googleStreamCandidate{cited: map[model.AnnotationItem]bool{}}
	describe := func(event *ChatCandidate) []string {
		var got []string
		for _, step := range state.steps(*event) {
			text := step.FinishReason
			for _, part := range step.Content.Parts {
				text += "|" + part.Text + part.ThoughtSignature
			}
			got = append(got, fmt.Sprintf("%s c%d s%d r%d", text, len(step.annotations), len(step.searches), len(step.code)))
		}
		return got
	}
	require.Equal(t, []string{"|ab c0 s0 r0"}, describe(groundedCandidate(t, `{"text":"ab","thoughtSignature":"one"}`, `{"webSearchQueries":["q"]}`)))
	require.Equal(t, []string{" c0 s0 r0"}, describe(groundedCandidate(t, `{"executableCode":{"code":"x"}}`, "null")))
	last := groundedCandidate(t, `{"text":"cd","thoughtSignature":"two"}`, `{"webSearchQueries":["q","r"],"groundingChunks":[{"web":{"uri":"u"}}],"groundingSupports":[{"segment":{"startIndex":1,"endIndex":3,"text":"bc"},"groundingChunkIndices":[0]}]}`)
	last.FinishReason = "STOP"
	require.Equal(t, []string{"|cd c1 s0 r0", "|one|two c0 s0 r0", "STOP c0 s2 r1"}, describe(last))
	require.Equal(t, []string{" c0 s0 r0"}, describe(groundedCandidate(t, "", `{"webSearchQueries":["q","r"]}`)))
	require.Equal(t, []string{" c0 s0 r0"}, describe(groundedCandidate(t, `{"codeExecutionResult":{"outcome":"OUTCOME_OK"}}`, "null")))
}
