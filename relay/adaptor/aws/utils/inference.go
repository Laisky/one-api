package utils

import (
	"math"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// OutputTokenLimit converts an output token limit to the 32-bit field of Bedrock's inference
// configuration. A larger limit becomes the largest value of the field instead of wrapping to
// a negative one. Parameters: limit is the requested or configured limit. Returns: the field.
func OutputTokenLimit(limit int) *int32 {
	if limit > math.MaxInt32 {
		return aws.Int32(math.MaxInt32)
	}
	if limit < math.MinInt32 {
		return aws.Int32(math.MinInt32)
	}
	return aws.Int32(int32(limit))
}
