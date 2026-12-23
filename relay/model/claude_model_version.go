package model

import (
	"strconv"
	"strings"
)

// ClaudeVersionAtLeast reports whether name is a Claude model of at least the
// given release, for rules that providers publish as "Claude 4.5 and later".
// Both naming schemes are understood ("claude-opus-4-8" and
// "claude-3-5-sonnet@20240620"); a name without a version is never at least any
// release. Parameters: name is a provider model name and major.minor the release.
func ClaudeVersionAtLeast(name string, major, minor int) bool {
	actualMajor, actualMinor, ok := claudeVersion(name)
	return ok && (actualMajor > major || (actualMajor == major && actualMinor >= minor))
}

// claudeVersion parses the release from a Claude model name, ignoring its
// release date. Parameters: name is a provider model name. Returns: the numbers
// and whether the name states them; a missing minor number is 0.
func claudeVersion(name string) (major, minor int, ok bool) {
	rest, isClaude := strings.CutPrefix(UndatedModelName(name), "claude-")
	if !isClaude {
		return 0, 0, false
	}
	parts := strings.FieldsFunc(rest, func(r rune) bool { return r == '-' || r == '.' || r == '@' })
	for index, part := range parts {
		number, isNumber := versionNumber(part)
		if !isNumber {
			continue
		}
		if index+1 < len(parts) {
			minor, _ = versionNumber(parts[index+1])
		}
		return number, minor, true
	}
	return 0, 0, false
}

// versionNumber parses a version component of at most two digits, which excludes
// release dates. Returns: the number and whether part is one.
func versionNumber(part string) (int, bool) {
	if len(part) == 0 || len(part) > 2 {
		return 0, false
	}
	number, err := strconv.Atoi(part)
	return number, err == nil && number >= 0
}
