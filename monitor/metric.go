package monitor

import (
	"github.com/Laisky/one-api/common/config"
)

// store holds the latest outcomes of each channel.
var store = make(map[int][]bool)
var metricSuccessChan = make(chan int, config.MetricSuccessChanSize)
var metricFailChan = make(chan int, config.MetricFailChanSize)

// consumeSuccess records a success of a channel.
func consumeSuccess(channelId int) {
	if len(store[channelId]) > config.MetricQueueSize {
		store[channelId] = store[channelId][1:]
	}
	store[channelId] = append(store[channelId], true)
}

// consumeFail records a failure of a channel. It returns whether the channel should be disabled,
// and its success rate.
func consumeFail(channelId int) (bool, float64) {
	if len(store[channelId]) > config.MetricQueueSize {
		store[channelId] = store[channelId][1:]
	}
	store[channelId] = append(store[channelId], false)
	successCount := 0
	for _, success := range store[channelId] {
		if success {
			successCount++
		}
	}
	successRate := float64(successCount) / float64(len(store[channelId]))
	if len(store[channelId]) < config.MetricQueueSize {
		return false, successRate
	}
	if successRate < config.MetricSuccessRateThreshold {
		store[channelId] = make([]bool, 0)
		return true, successRate
	}
	return false, successRate
}

// consumeMetrics records the outcomes of the relay attempts and disables a channel whose
// success rate is too low. It is the only user of store, and never returns.
func consumeMetrics() {
	for {
		select {
		case channelId := <-metricSuccessChan:
			consumeSuccess(channelId)
		case channelId := <-metricFailChan:
			if disable, successRate := consumeFail(channelId); disable {
				go MetricDisableChannel(channelId, successRate)
			}
		}
	}
}

func init() {
	if config.EnableMetric {
		go consumeMetrics()
	}
}

// Emit reports the outcome of one relay attempt for the success rate of its channel. It does
// nothing unless the metric is enabled. Parameters: channelId is the channel and success tells
// whether it answered.
func Emit(channelId int, success bool) {
	if !config.EnableMetric {
		return
	}
	go func() {
		if success {
			metricSuccessChan <- channelId
		} else {
			metricFailChan <- channelId
		}
	}()
}
