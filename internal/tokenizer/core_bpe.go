package tiktoken

import (
	"math"
	"regexp"
	"runtime"
	"strings"

	"github.com/Laisky/errors/v2"
	"github.com/dlclark/regexp2"
)

type CoreBPE struct {
	canonicalOrdinary    *canonicalMatcher
	encoder              map[string]int
	decoder              map[int]string
	specialTokensEncoder map[string]int
	specialTokensDecoder map[int]string
	tlRegex              *regexp2.Regexp
	tlSpecialRegex       *regexp2.Regexp
}

// NewCoreBPE constructs the upstream core and selects an exact supported ordinary matcher.
func NewCoreBPE(encoder map[string]int, specialTokensEncoder map[string]int, pattern string) (*CoreBPE, error) {
	regex, err := regexp2.Compile(pattern, regexp2.None)
	if err != nil {
		return nil, errors.Wrap(err, "error compiling regex")
	}

	specialRegexStrs := make([]string, 0, len(specialTokensEncoder))
	for k := range specialTokensEncoder {
		specialRegexStrs = append(specialRegexStrs, regexp.QuoteMeta(k))
	}
	specialRegex, err := regexp2.Compile(strings.Join(specialRegexStrs, "|"), regexp2.None)
	if err != nil {
		return nil, errors.Wrap(err, "error compiling special regex")
	}

	decoder := make(map[int]string, len(encoder))
	for k, v := range encoder {
		decoder[v] = k
	}

	if len(encoder) != len(decoder) {
		return nil, errors.New("encoder and decoder map sizes are different")
	}

	specialTokensDecoder := make(map[int]string, len(specialTokensEncoder))
	for k, v := range specialTokensEncoder {
		specialTokensDecoder[v] = k
	}

	canonical := canonicalOrdinaryRegexp(pattern)
	// A configured finite deadline is part of the original matcher contract.
	// Test the captured instance timeout, not the mutable package default.
	if regex.MatchTimeout != math.MaxInt64 {
		canonical = nil
	}

	return &CoreBPE{
		encoder:              encoder,
		canonicalOrdinary:    canonical,
		specialTokensEncoder: specialTokensEncoder,
		decoder:              decoder,
		specialTokensDecoder: specialTokensDecoder,
		tlRegex:              regex,
		tlSpecialRegex:       specialRegex,
	}, nil
}

func (bp *CoreBPE) encodeNative(text string, allowedSpecial map[string]any) []int {
	specialRegex := bp.tlSpecialRegex
	regex := bp.tlRegex
	ret := []int{}
	textRunes := []rune(text)

	start := 0
	for {
		var nextSpecial []int
		startFind := start
		for {
			// Find the next allowed special token, if any
			temp := cutRunes(textRunes, startFind, len(textRunes))
			nextSpecial = findRegex2StringIndex(temp, specialRegex)
			if nextSpecial != nil {
				token := cutRunes(textRunes, startFind+nextSpecial[0], startFind+nextSpecial[1])
				if _, ok := allowedSpecial[token]; ok {
					break
				}
				startFind += nextSpecial[1]
			} else {
				break
			}
		}

		end := len(textRunes)
		if nextSpecial != nil {
			end = start + nextSpecial[0]
		}

		// Okay, here we go, compare this logic to _encode_ordinary_native
		for _, mat := range findRegex2AllStringMatchIndex(cutRunes(textRunes, start, end), regex) {
			piece := cutRunes(textRunes, start+mat[0], start+mat[1])
			ret = bp.appendOrdinaryPiece(ret, piece)
		}

		if nextSpecial != nil {
			temp := cutRunes(textRunes, start+nextSpecial[0], start+nextSpecial[1])
			token := bp.specialTokensEncoder[temp]
			ret = append(ret, token)
			start = start + nextSpecial[1]
		} else {
			break
		}
	}

	return ret
}

// encodeOrdinaryNative preserves full token IDs, using the canonical path only for a supported pattern.
func (bp *CoreBPE) encodeOrdinaryNative(text string) []int {
	if bp.canonicalOrdinary != nil {
		return bp.encodeCanonicalOrdinary(text, runtime.Gosched)
	}
	return bp.appendOrdinaryRegexp2([]int{}, text)
}

func (bp *CoreBPE) appendOrdinaryRegexp2(dst []int, text string) []int {
	textRunes := []rune(text)
	for _, match := range findRegex2AllStringMatchIndex(text, bp.tlRegex) {
		dst = bp.appendOrdinaryPiece(dst, cutRunes(textRunes, match[0], match[1]))
	}
	return dst
}

func (bp *CoreBPE) appendOrdinaryPiece(dst []int, piece string) []int {
	if token, ok := bp.encoder[piece]; ok {
		return append(dst, token)
	}
	return append(dst, bytePairEncode([]byte(piece), bp.encoder)...)
}

func (bpe *CoreBPE) decodeNative(tokens []int) []byte {
	ret := make([]byte, 0, len(tokens)*2)
	for _, token := range tokens {
		tokenBytes, ok := bpe.decoder[token]
		if !ok {
			tokenBytes = bpe.specialTokensDecoder[token]
		}
		if len(tokenBytes) > 0 {
			ret = append(ret, tokenBytes...)
		}
	}
	return ret
}

func findRegex2StringIndex(text string, reg *regexp2.Regexp) []int {
	m, _ := reg.FindStringMatch(text)
	if m == nil {
		return nil
	}
	result := make([]int, 2)
	result[0] = m.Index
	result[1] = m.Index + m.Length
	return result
}

func findRegex2AllStringMatchIndex(text string, reg *regexp2.Regexp) [][]int {
	var matches [][]int
	m, _ := reg.FindStringMatch(text)
	for m != nil {
		result := make([]int, 2)
		result[0] = m.Index
		result[1] = m.Index + m.Length
		matches = append(matches, result)
		m, _ = reg.FindNextMatch(m)
	}
	return matches
}

func cutRunes(runes []rune, start, end int) string {
	if start < 0 {
		start = 0
	}
	if end > len(runes) {
		end = len(runes)
	}
	return string(runes[start:end])
}
