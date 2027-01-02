package deepseek

import (
	"github.com/Laisky/one-api/relay/adaptor"
	"github.com/Laisky/one-api/relay/billing/ratio"
)

// deepseekPricingWindowsWithHolidays prepends national holiday off-peak prices
// to an existing UTC schedule. Parameters are inclusive/exclusive ISO date bounds
// and off-peak USD/M input, cached-input and output prices. It returns independent
// windows clipped to the caller's pricing era; bridge windows are built separately.
// Sources, verified 2027-01-02:
//
//   - https://api-docs.deepseek.com/quick_start/pricing/
//
//   - https://www.bjdch.gov.cn/zwgk/hygq/202601/t20260123_4459144.html
//
//   - https://www.forestry.gov.cn/lyj/1/szxx/20261105/695102.html
//
// These are the published 2026 and 2027 national dates, never a recurring lunar calendar.
// All peak hours are within the same Beijing and UTC calendar day, so full-day
// UTC exceptions are billing-equivalent. Working weekends stay off-peak.
func deepseekPricingWindowsWithHolidays(dateFrom, dateTo string, input, cachedInput, output float64) []adaptor.TimeWindow {
	var windows []adaptor.TimeWindow
	for _, dates := range adaptor.ChinaPublicHolidayDateRanges() {
		start, end := dates[0], dates[1]
		if dateFrom != "" && start < dateFrom {
			start = dateFrom
		}
		if dateTo != "" && end > dateTo {
			end = dateTo
		}
		if start >= end {
			continue
		}
		windows = append(windows, adaptor.TimeWindow{
			Name: "deepseek-holiday-" + dates[0], TimeZone: "UTC", DateFrom: start, DateTo: end,
			Ranges: []adaptor.ClockRange{{Start: "00:00", End: "00:00"}},
			Overlay: adaptor.ModelConfig{
				Ratio:            input * ratio.MilliTokensUsd,
				CachedInputRatio: cachedInput * ratio.MilliTokensUsd,
				CompletionRatio:  output / input,
			},
		})
	}
	return append(windows, deepseekPricingWindows(dateFrom, dateTo, input, cachedInput, output)...)
}
