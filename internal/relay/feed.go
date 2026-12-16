package relay

import "strings"

const (
	minimumTrackDistanceKM  = 2
	maxRunningPaceSeconds   = 8 * 60
	minOtherDurationSeconds = 60
)

type feedStatus int

const (
	feedIncluded feedStatus = iota
	feedShortDistance
	feedSlowPace
	feedShortDuration
	feedHidden
	feedStatusCount
)

type feedCounts [feedStatusCount]int

func (counts *feedCounts) include(status feedStatus) bool {
	counts[status]++
	return status == feedIncluded
}

type feedSnapshot struct {
	body   []byte
	counts feedCounts
}

func classifyForFeed(kind string, distanceKM, minutes float64, measured activityMeasurements) feedStatus {
	// Earlier rows lack precise measurements for some activity types.
	if measured.durationSeconds == 0 {
		measured.durationSeconds = minutes * 60
	}
	if isFootTrackKind(kind) {
		if measured.distanceKM == 0 {
			measured.distanceKM = distanceKM
		}
		if measured.distanceKM < minimumTrackDistanceKM {
			return feedShortDistance
		}
		if kind == "run" && measured.durationSeconds >= maxRunningPaceSeconds*measured.distanceKM {
			return feedSlowPace
		}
	} else if measured.durationSeconds < minOtherDurationSeconds {
		return feedShortDuration
	}
	return feedIncluded
}

func classifyRecordForFeed(id, kind string, distanceKM, minutes float64, measured activityMeasurements) feedStatus {
	if kind == "hike" && distanceKM > 0 && strings.HasPrefix(id, "zepp-") {
		return feedIncluded
	}
	return classifyForFeed(kind, distanceKM, minutes, measured)
}

func (item activity) feedStatus() feedStatus {
	return classifyRecordForFeed(item.ID, item.Kind, item.DistanceKM, item.DurationMinutes, item.measurements)
}

func feedMetrics(kind string, distanceKM, minutes float64, measured activityMeasurements) (float64, float64) {
	exactMinutes := minutes
	if measured.durationSeconds > 0 {
		exactMinutes = measured.durationSeconds / 60
	}
	// Keep the established distance precision and use the measured distance
	// if rounding would put the workout outside the publication thresholds.
	if isFootTrackKind(kind) && measured.distanceKM > 0 &&
		(classifyForFeed(kind, distanceKM, minutes, activityMeasurements{}) != feedIncluded ||
			classifyForFeed(kind, distanceKM, exactMinutes, activityMeasurements{}) != feedIncluded) {
		distanceKM = measured.distanceKM
	}
	return distanceKM, exactMinutes
}
