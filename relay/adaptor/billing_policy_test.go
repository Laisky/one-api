package adaptor

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestModelBillingPolicyLookupInstallation checks that the installed catalog
// lookup is consulted and that clearing it declares no policy. The test swaps
// process-wide state, so it is sequential and restores the previous lookup.
// Parameter t reports failures.
func TestModelBillingPolicyLookupInstallation(t *testing.T) {
	previous := modelBillingPolicyLookup.Load()
	t.Cleanup(func() { modelBillingPolicyLookup.Store(previous) })

	SetModelBillingPolicyLookup(func(modelName string) (ModelBillingPolicy, bool) {
		if strings.EqualFold(strings.TrimSpace(modelName), "policy-model") {
			return ModelBillingPolicy{CaptureRawUsageReceipt: true}, true
		}
		return ModelBillingPolicy{}, false
	})
	policy, declared := LookupModelBillingPolicy(" POLICY-MODEL ")
	require.True(t, declared)
	require.True(t, policy.CaptureRawUsageReceipt)
	_, declared = LookupModelBillingPolicy("other-model")
	require.False(t, declared)

	SetModelBillingPolicyLookup(nil)
	_, declared = LookupModelBillingPolicy("policy-model")
	require.False(t, declared)
}
