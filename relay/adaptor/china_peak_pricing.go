package adaptor

// ChinaPublicHolidayDateRanges returns fresh, verified inclusive/exclusive
// national holiday date ranges for 2026 and 2027. Working weekends remain
// off-peak when a provider's tariff explicitly says weekends are idle.
// Sources: https://www.bjdch.gov.cn/zwgk/hygq/202601/t20260123_4459144.html
// and https://www.forestry.gov.cn/lyj/1/szxx/20261105/695102.html
func ChinaPublicHolidayDateRanges() [][2]string {
	return [][2]string{
		{"2026-01-01", "2026-01-04"},
		{"2026-02-15", "2026-02-24"},
		{"2026-04-04", "2026-04-07"},
		{"2026-05-01", "2026-05-06"},
		{"2026-06-19", "2026-06-22"},
		{"2026-09-25", "2026-09-28"},
		{"2026-10-01", "2026-10-08"},
		{"2027-01-01", "2027-01-04"},
		{"2027-02-05", "2027-02-14"},
		{"2027-04-03", "2027-04-06"},
		{"2027-05-01", "2027-05-06"},
		{"2027-06-09", "2027-06-10"},
		{"2027-09-15", "2027-09-16"},
		{"2027-10-01", "2027-10-08"},
	}
}

// ChinaWeekdayPeakWindows returns Shanghai weekday peak windows, preceded by
// the verified holiday exceptions. The caller supplies provider-specific
// pricing ratios, ensuring no assumption about the provider's currency.
func ChinaWeekdayPeakWindows(offPeak, peak ModelConfig) []TimeWindow {
	windows := make([]TimeWindow, 0, len(ChinaPublicHolidayDateRanges())+1)
	for _, dates := range ChinaPublicHolidayDateRanges() {
		windows = append(windows, TimeWindow{
			Name: "china-holiday-" + dates[0], TimeZone: "Asia/Shanghai",
			DateFrom: dates[0], DateTo: dates[1],
			Ranges:  []ClockRange{{Start: "00:00", End: "00:00"}},
			Overlay: offPeak.Clone(),
		})
	}
	return append(windows, TimeWindow{
		Name: "china-weekday-peak", TimeZone: "Asia/Shanghai",
		DaysOfWeek: []int{1, 2, 3, 4, 5}, Ranges: []ClockRange{
			{Start: "09:00", End: "12:00"},
			{Start: "14:00", End: "18:00"},
		},
		Overlay: peak.Clone(),
	})
}
