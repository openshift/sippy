package util

import (
	"fmt"
	"math"
	gourl "net/url"
	"regexp"
	"strconv"
	"time"

	"cloud.google.com/go/civil"
	v1 "github.com/openshift/sippy/pkg/apis/sippy/v1"
)

// TruncateAligned rounds t down to the nearest multiple of factor, aligned to a
// timezone offset. For example, with factor=12h and offset=4h,
// boundaries land at 04:00 and 16:00 UTC.
func TruncateAligned(t time.Time, factor, offset time.Duration) time.Time {
	if factor <= 0 {
		return t
	}
	return t.Add(-offset).Truncate(factor).Add(offset)
}

type FailureGroupStats struct {
	Count      int
	CountPrev  int
	Median     int
	MedianPrev int
	Avg        int
	AvgPrev    int
}

func StrSliceContains(strSlice []string, elem string) bool {
	for _, s := range strSlice {
		if s == elem {
			return true
		}
	}
	return false
}

func StrSliceContainsEither(strSlice []string, elem1, elem2 string) bool {
	for _, s := range strSlice {
		if s == elem1 || s == elem2 {
			return true
		}
	}
	return false
}

// PeriodToDates takes a period name such as twoDay or default, and
// converts to start, boundary, and end times.
func PeriodToDates(period string, reportEnd time.Time) (start, boundary, end time.Time) {
	if period == "twoDay" {
		start = reportEnd.Add(-9 * 24 * time.Hour)
		boundary = reportEnd.Add(-2 * 24 * time.Hour)
	} else {
		start = reportEnd.Add(-14 * 24 * time.Hour)
		boundary = reportEnd.Add(-7 * 24 * time.Hour)
	}
	end = reportEnd

	return start, boundary, end
}

func GetReportEnd(pinnedTime *time.Time) time.Time {
	if pinnedTime == nil {
		return time.Now()
	}

	return *pinnedTime
}

func IsNeverStable(variants []string) bool {
	for _, variant := range variants {
		if variant == "never-stable" {
			return true
		}
	}

	return false
}

// ConvertNaNToZero prevents attempts to marshal the NaN zero-value of a float64 in go by converting to 0.
func ConvertNaNToZero(f float64) float64 {
	if math.IsNaN(f) {
		return 0.0
	}

	return f
}

func URLForJob(dashboard, jobName string) *gourl.URL {
	url := &gourl.URL{
		Scheme: "https",
		Host:   "testgrid.k8s.io",
		Path:   fmt.Sprintf("/%s", gourl.PathEscape(dashboard)),
	}
	// this is a non-standard fragment honored by test-grid
	url.Fragment = gourl.PathEscape(jobName)

	return url
}

func CivilDatePtr(year int, month time.Month, day int) *civil.Date {
	d := civil.Date{Year: year, Month: month, Day: day}
	return &d
}

// releaseRelativeRE is a custom format we allow for times relative to now, or a releases ga date
// (i.e. now-7d, ga-30d, ga, etc
var releaseRelativeRE = regexp.MustCompile(`^(now|ga|end)(?:-([0-9]+)([d]))?$`)

// ParseCRReleaseTime parses the time for component readiness. The string can be a fully qualified
// RFC8339 string, or a custom "relative to now/ga" string we support for views. (examples: now, now-7d,
// ga, ga-30d, end-90d)
//
// It then adjusts the time based on a rounding factor if queried for "today". This is essentially a cache window used to keep
// results consistent as various sub-queries are run for components/features. If the round factor of
// 4h is used and a timeStr is provided which matches today, the timeStr will be rounded down to the nearest
// even 4h. i.e. 04:00, 08:00, 12:00, etc.
//
// isStart indicates if a relative time string should round down (base/sample start time), or up (base/sample end time).
// i.e. isStart=true, we would round down to 00:00:00 for the resulting times date.
// For isStart=false we would round up to 23:59:59.
//
// endTime must be specified if your timeStr uses the end directive. (end-90d) Otherwise it is not required or used.
func ParseCRReleaseTime(allReleases []v1.Release, release, timeStr string, isStart bool, endTime *time.Time, crTimeRoundingFactor, crTimeRoundingOffset time.Duration) (time.Time, error) {
	return ParseCRReleaseTimeAt(time.Now(), allReleases, release, timeStr, isStart, endTime, crTimeRoundingFactor, crTimeRoundingOffset)
}

// ParseCRReleaseTimeAt is ParseCRReleaseTime resolved against the given reference time instead of
// the wall clock, so callers that pin a clock (such as seed-data) resolve "now" and "today" consistently.
func ParseCRReleaseTimeAt(now time.Time, allReleases []v1.Release, release, timeStr string, isStart bool, endTime *time.Time, crTimeRoundingFactor, crTimeRoundingOffset time.Duration) (time.Time, error) {
	now = now.UTC()

	var relTime time.Time

	gaDateMap := map[string]time.Time{}
	for _, r := range allReleases {
		if r.GADate != nil {
			gaDateMap[r.Release] = r.GADate.In(time.UTC)
		}
	}

	// Check if the time parses as our custom format for times relative to now/ga:
	matches := releaseRelativeRE.FindStringSubmatch(timeStr)
	if matches != nil {
		switch matches[1] {
		case "now":
			relTime = now
		case "ga":
			var ok bool
			relTime, ok = gaDateMap[release]
			if !ok {
				return time.Time{}, fmt.Errorf("unable to find ga date for %s", release)
			}
		case "end":
			if endTime == nil {
				return time.Time{}, fmt.Errorf("caller provided no end time for %s", timeStr)
			}
			if !isStart {
				return time.Time{}, fmt.Errorf("cannot calculate a relative end date for an end date: %s", timeStr)
			}
			relTime = *endTime
		}
		return AdjustReleaseTimeAt(now, relTime, isStart, matches[2], crTimeRoundingFactor, crTimeRoundingOffset), nil
	}

	// Parse as a fully qualified timestamp:
	var err error
	relTime, err = time.Parse(time.RFC3339, timeStr)
	if err != nil {
		return relTime, err
	}
	relTime = relTime.UTC()

	// Apply the rounding factor; compare dates in UTC so equivalent instants with other offsets match "today".
	// Only boundaries that have not yet passed stand in for "now" and need a stable cache key. An explicit
	// past boundary, such as the exclusive end of a historical regression window, must be kept exactly.
	if crTimeRoundingFactor > 0 && civil.DateOf(now) == civil.DateOf(relTime.UTC()) && !relTime.Before(now) {
		relTime = TruncateAligned(now, crTimeRoundingFactor, crTimeRoundingOffset)
	}
	return relTime, nil
}

func AdjustReleaseTime(relTime time.Time, isStart bool, daysAdjustment string, crTimeRoundingFactor, crTimeRoundingOffset time.Duration) time.Time {
	return AdjustReleaseTimeAt(time.Now(), relTime, isStart, daysAdjustment, crTimeRoundingFactor, crTimeRoundingOffset)
}

// AdjustReleaseTimeAt is AdjustReleaseTime with an explicit reference time deciding what "today" is
// when rounding an end time.
func AdjustReleaseTimeAt(now, relTime time.Time, isStart bool, daysAdjustment string, crTimeRoundingFactor, crTimeRoundingOffset time.Duration) time.Time {
	now = now.UTC()
	relTime = relTime.UTC()
	// adjust by number of days:
	adjustDays, _ := strconv.ParseInt(daysAdjustment, 10, 64)
	adjustDur := time.Duration(adjustDays) * 24 * time.Hour
	relTime = relTime.Add(-adjustDur)
	// Now round to start/end of day as appropriate:
	if isStart {
		relTime = time.Date(relTime.Year(), relTime.Month(), relTime.Day(), 0, 0, 0, 0, time.UTC)

	} else {
		// Apply the rounding factor if using today:
		if crTimeRoundingFactor > 0 && civil.DateOf(now) == civil.DateOf(relTime) {
			relTime = TruncateAligned(now, crTimeRoundingFactor, crTimeRoundingOffset)
		} else {
			// otherwise round up to end of day
			relTime = time.Date(relTime.Year(), relTime.Month(), relTime.Day(), 23, 59, 59, 0, time.UTC)
		}
	}
	return relTime
}
