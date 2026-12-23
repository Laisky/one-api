package monitor

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/Laisky/one-api/common/config"
)

// TestOutcomesOfBothKindsShareOneConsumer proves that successes and failures arriving
// together are recorded without a concurrent access to the store, which would end the process.
func TestOutcomesOfBothKindsShareOneConsumer(t *testing.T) {
	const channel, outcomes = 939841, 200
	threshold := config.MetricSuccessRateThreshold
	config.MetricSuccessRateThreshold = 0 // nothing is disabled
	t.Cleanup(func() { config.MetricSuccessRateThreshold = threshold })
	go consumeMetrics()
	var senders sync.WaitGroup
	for _, outcome := range []chan int{metricSuccessChan, metricFailChan} {
		senders.Go(func() {
			for i := range outcomes {
				outcome <- channel + i
			}
		})
	}
	senders.Wait()
	require.Eventually(t, func() bool { return len(metricSuccessChan)+len(metricFailChan) == 0 }, 5*time.Second, time.Millisecond)
}
