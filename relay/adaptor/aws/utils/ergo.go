package utils

import (
	"slices"
	"strings"

	"github.com/Laisky/errors/v2"
)

const (
	ErgoGlobal = "global.amazon.ergo-1.0"
	ErgoUS     = "us.amazon.ergo-1.0"
)

func IsErgoModel(name string) bool { return name == ErgoGlobal || name == ErgoUS }

// ErgoTarget preserves the explicitly selected residency profile and only
// accepts documented source regions. A same-scope system profile ARN override
// is forwarded verbatim. An opaque application/profile override cannot prove
// residency and is refused rather than silently replaced. No bare model ID
// gets converted to global.
func ErgoTarget(model, override, region string) (string, error) {
	us := []string{"us-east-1", "us-east-2", "us-west-1", "us-west-2"}
	global := []string{"ca-central-1", "ca-west-1", "eu-central-1", "eu-central-2", "eu-north-1", "eu-south-1", "eu-south-2", "eu-west-1", "eu-west-2", "eu-west-3", "ap-east-2", "ap-northeast-1", "ap-northeast-2", "ap-northeast-3", "ap-south-1", "ap-south-2", "ap-southeast-1", "ap-southeast-2", "ap-southeast-3", "ap-southeast-4", "ap-southeast-5", "ap-southeast-6", "ap-southeast-7", "il-central-1", "af-south-1", "mx-central-1", "sa-east-1"}
	if !IsErgoModel(model) || (!slices.Contains(us, region) && (model != ErgoGlobal || !slices.Contains(global, region))) {
		return "", errors.New("selected Amazon Ergo inference profile is not available from the channel region")
	}
	override = strings.TrimSpace(override)
	if override == "" || override == model {
		return model, nil
	}
	fields := strings.SplitN(override, ":", 6)
	if len(fields) == 6 && fields[0] == "arn" && fields[1] == "aws" && fields[2] == "bedrock" && fields[3] == region && fields[5] == "inference-profile/"+model {
		return override, nil
	}
	return "", errors.New("Amazon Ergo profile override does not prove the selected residency; use its exact system profile ID or equivalent ARN")
}
