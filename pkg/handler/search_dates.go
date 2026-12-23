package handler

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	flexibleDateStandardFormats = [...]string{
		"2006-01-02", "2006/01/02", "01-02-2006", "01/02/2006", "02-01-2006", "02/01/2006",
		"Jan 2, 2006", "January 2, 2006",
	}
	flexibleDateMonthYear = regexp.MustCompile(`^(\d{4})\s+([A-Za-z]+)$|^([A-Za-z]+)\s+(\d{4})$`)
	flexibleDateDMY       = regexp.MustCompile(`^(\d{1,2})[-\s]+([A-Za-z]+)[-\s]+(\d{4})$`)
	flexibleDateMDY       = regexp.MustCompile(`^([A-Za-z]+)[-\s]+(\d{1,2})[-\s]+(\d{4})$`)
	flexibleDateYMD       = regexp.MustCompile(`^(\d{4})[-\s]+([A-Za-z]+)[-\s]+(\d{1,2})$`)
	flexibleDateDaysAgo   = regexp.MustCompile(`^(\d+)\s+days?\s+ago$`)

	flexibleDateMonths = map[string]time.Month{
		"january": time.January, "jan": time.January,
		"february": time.February, "feb": time.February,
		"march": time.March, "mar": time.March,
		"april": time.April, "apr": time.April,
		"may":  time.May,
		"june": time.June, "jun": time.June,
		"july": time.July, "jul": time.July,
		"august": time.August, "aug": time.August,
		"september": time.September, "sep": time.September, "sept": time.September,
		"october": time.October, "oct": time.October,
		"november": time.November, "nov": time.November,
		"december": time.December, "dec": time.December,
	}
)

// parseFlexibleDate reads a date filter. A month without a day is its first
// day, with wholeMonth set. now's own calendar day is today.
func parseFlexibleDate(raw string, now time.Time) (date time.Time, wholeMonth bool, err error) {
	value := strings.TrimSpace(raw)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	if date, ok := searchMonth(value, today); ok {
		return date, true, nil
	}
	date, ok := searchDate(value, today)
	if !ok {
		return time.Time{}, false, invalidArguments(fmt.Sprintf("unable to parse date: %s", value))
	}
	return date, false, nil
}

// searchMonth reads "July 2025", "2025 July" or "July", the last being its
// most recent occurrence, this month included.
func searchMonth(value string, today time.Time) (time.Time, bool) {
	if m := flexibleDateMonthYear.FindStringSubmatch(value); m != nil {
		if m[1] != "" {
			return namedMonthDate(m[1], m[2], "1")
		}
		return namedMonthDate(m[4], m[3], "1")
	}
	month, ok := flexibleDateMonths[strings.ToLower(value)]
	if !ok {
		return time.Time{}, false
	}
	year := today.Year()
	if month > today.Month() {
		year--
	}
	return time.Date(year, month, 1, 0, 0, 0, 0, time.UTC), true
}

func searchDate(value string, today time.Time) (time.Time, bool) {
	lower := strings.ToLower(value)
	switch lower {
	case "today":
		return today, true
	case "yesterday":
		return today.AddDate(0, 0, -1), true
	case "tomorrow":
		return today.AddDate(0, 0, 1), true
	}
	if m := flexibleDateDaysAgo.FindStringSubmatch(lower); m != nil {
		days, err := strconv.Atoi(m[1])
		if err != nil {
			return time.Time{}, false
		}
		return today.AddDate(0, 0, -days), true
	}
	if m := flexibleDateDMY.FindStringSubmatch(value); m != nil {
		return namedMonthDate(m[3], m[2], m[1])
	}
	if m := flexibleDateMDY.FindStringSubmatch(value); m != nil {
		return namedMonthDate(m[3], m[1], m[2])
	}
	if m := flexibleDateYMD.FindStringSubmatch(value); m != nil {
		return namedMonthDate(m[1], m[2], m[3])
	}
	for _, format := range flexibleDateStandardFormats {
		if date, err := time.Parse(format, value); err == nil {
			return date, true
		}
	}
	return time.Time{}, false
}

func namedMonthDate(year, month, day string) (time.Time, bool) {
	mon, ok := flexibleDateMonths[strings.ToLower(month)]
	if !ok {
		return time.Time{}, false
	}
	y, _ := strconv.Atoi(year)
	d, _ := strconv.Atoi(day)
	date := time.Date(y, mon, d, 0, 0, 0, 0, time.UTC)
	return date, date.Day() == d
}

func buildDateFilters(before, after, on, during string, now time.Time) (map[string]string, error) {
	if on != "" && (during != "" || before != "" || after != "") {
		return nil, invalidArguments("'on' cannot be combined with other date filters")
	}
	if during != "" && (before != "" || after != "") {
		return nil, invalidArguments("'during' cannot be combined with 'before' or 'after'")
	}
	out := make(map[string]string)
	dates := make(map[string]time.Time)
	for _, filter := range [][2]string{{"on", on}, {"during", during}, {"after", after}, {"before", before}} {
		key, value := filter[0], filter[1]
		if value == "" {
			continue
		}
		date, wholeMonth, err := parseFlexibleDate(value, now)
		if err != nil {
			return nil, invalidArguments(fmt.Sprintf("invalid '%s' date: %s", key, err.Error()))
		}
		if key == "during" && wholeMonth {
			// Slack leaves the named day out of both after: and before:.
			out["after"] = date.AddDate(0, 0, -1).Format(time.DateOnly)
			out["before"] = date.AddDate(0, 1, 0).Format(time.DateOnly)
			continue
		}
		out[key], dates[key] = date.Format(time.DateOnly), date
	}
	if after != "" && before != "" && dates["after"].After(dates["before"]) {
		return nil, invalidArguments("'after' date is after 'before' date")
	}
	return out, nil
}
