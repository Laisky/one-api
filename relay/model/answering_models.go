package model

import (
	"regexp"
	"strings"
)

// AnsweringModels states which models can have done the work of a request besides the
// one it is billed as. It is a settlement input only. Treat it as immutable once it is
// assigned to a Usage, because copies of the usage share it.
type AnsweringModels struct {
	// Served lists the models the provider named in its answer. Without Listed it holds
	// only names that differ from the requested model (see SameModelName).
	Served []string
	// Listed lists the provider names of the models that the request let the provider
	// choose from in addition to the requested one. Each of them has a price.
	Listed []string
}

// modelRelease matches the release date that ends a provider's model name, with the
// revision that Bedrock appends to it: 2024-08-06, 20250514, 250615, 0613, 2411 or
// 05-20.
var modelRelease = regexp.MustCompile(`^(.+?)[-@](20\d{2}-[01]\d-[0-3]\d|20\d{2}[01]\d[0-3]\d|2\d[01]\d[0-3]\d|[01]\d-[0-3]\d|[01]\d[0-3]\d|2\d[01]\d)(?:-v\d+)?$`)

// SameModelName reports whether two names stand for the same model with the same price,
// as a provider's answer and a request often spell it: case, a publisher prefix, a
// release date, "-latest", a variant tag such as ":free" that only one of them has, and
// a dot or hyphen inside a version do not matter. Two names with different release dates
// are different models. Parameters: left and right are provider model names.
func SameModelName(left, right string) bool {
	if strings.EqualFold(strings.TrimSpace(left), strings.TrimSpace(right)) {
		return true
	}
	a, b := splitModelName(left), splitModelName(right)
	return a.sameFamily(b) && (strings.HasSuffix(a.release, b.release) || strings.HasSuffix(b.release, a.release))
}

// SameModelFamily reports whether two names differ at most in what SameModelName ignores
// and in their release dates. Parameters: left and right are provider model names.
func SameModelFamily(left, right string) bool {
	return splitModelName(left).sameFamily(splitModelName(right))
}

// modelNameParts is a provider model name without what varies between spellings.
type modelNameParts struct {
	name, release, tag string
}

// sameFamily reports whether the parts name releases of one model. Parameters: other are
// the parts of the other name.
func (parts modelNameParts) sameFamily(other modelNameParts) bool {
	return parts.name != "" && parts.name == other.name && (parts.tag == "" || other.tag == "" || parts.tag == other.tag)
}

// splitModelName separates the parts of a model name that SameModelName compares.
// Parameters: name is the provider model name. Returns: its parts, where release holds
// only digits.
func splitModelName(name string) modelNameParts {
	name = strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(name, "ft:") {
		return modelNameParts{name: name} // the tags of a fine-tuned model identify it
	}
	var parts modelNameParts
	name, parts.tag, _ = strings.Cut(name[strings.LastIndexByte(name, '/')+1:], ":")
	// Bedrock separates the region and the publisher with dots.
	for {
		publisher, rest, dotted := strings.Cut(name, ".")
		if !dotted || rest == "" || publisher == "" || strings.Trim(publisher, "abcdefghijklmnopqrstuvwxyz") != "" {
			break
		}
		name = rest
	}
	name = strings.TrimSuffix(name, "-latest")
	if match := modelRelease.FindStringSubmatch(name); match != nil {
		name, parts.release = match[1], strings.ReplaceAll(match[2], "-", "")
	}
	parts.name = strings.ReplaceAll(name, ".", "-")
	return parts
}
