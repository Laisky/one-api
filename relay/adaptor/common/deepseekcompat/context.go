package deepseekcompat

import (
	"github.com/Laisky/one-api/relay/meta"
)

// UsesDeepSeekToolReceiptContract reports whether the planned dispatch target
// uses DeepSeek's undocumented paid-tool receipt contract. info is the current
// dispatch metadata. A full endpoint override replaces the channel/base target;
// the previously observed request URL is deliberately ignored after retries.
func UsesDeepSeekToolReceiptContract(info *meta.Meta) bool {
	if info == nil {
		return false
	}
	if endpoint := info.UpstreamEndpointURLOverride(); endpoint != "" {
		return HostUsesDeepSeekAPIContract(endpoint)
	}
	return UsesDeepSeekAPIContract(info)
}
