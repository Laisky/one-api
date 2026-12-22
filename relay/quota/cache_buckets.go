package quota

import "slices"

// ContradictoryCacheBucketsReason labels a charge whose receipt reports more cache
// traffic than prompt tokens, so the split of the prompt had to be decided here.
const ContradictoryCacheBucketsReason = "cache_buckets_exceed_prompt"

// cacheBucket is one class of prompt tokens with its price.
type cacheBucket struct {
	// tokens is the reported count and receives the billable one.
	tokens *int
	// price is the group-adjusted price of one token.
	price float64
}

// fitCacheBuckets fits the cache classes of a prompt that includes them into that
// prompt. When they add up to more, every prompt token is still billed once and
// the cheapest classes give way, so a contradictory receipt is never settled below
// its highest consistent reading. Parameters: prompt is the prompt count and
// buckets are the classes, whose counts are reduced in place. Returns: the prompt
// tokens outside every class, and whether the counts contradicted the prompt.
func fitCacheBuckets(prompt int, buckets ...cacheBucket) (remaining int, contradictory bool) {
	remaining = max(prompt, 0)
	slices.SortStableFunc(buckets, func(a, b cacheBucket) int {
		switch {
		case a.price > b.price:
			return -1
		case a.price < b.price:
			return 1
		default:
			return 0
		}
	})
	for _, bucket := range buckets {
		if *bucket.tokens > remaining {
			*bucket.tokens, contradictory = remaining, true
		}
		remaining -= *bucket.tokens
	}
	return remaining, contradictory
}
