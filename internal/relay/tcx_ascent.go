package relay

import (
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	tcxAltitudeGap       = time.Minute
	tcxAltitudeNoise     = 3.0 // metres
	tcxMaxVerticalSpeed  = 2.0 // metres per second
	tcxAltitudeJumpSlack = 5.0 // metres
)

func tcxAscent(laps []tcxLap) *float64 {
	var total float64
	var measured bool
	var previousTime time.Time
	altitudes := []float64{}
	endSegment := func() {
		if len(altitudes) >= 3 && slices.ContainsFunc(altitudes, func(metres float64) bool { return metres != 0 }) {
			total += climbInSegment(altitudes)
			measured = true
		}
		altitudes = altitudes[:0]
		previousTime = time.Time{}
	}
	for _, lap := range laps {
		if len(lap.Tracks) == 0 {
			endSegment()
		}
		for index, track := range lap.Tracks {
			if index > 0 || len(track.Points) == 0 {
				endSegment()
			}
			for _, point := range track.Points {
				when := parseDate(strings.TrimSpace(point.Time))
				altitude, err := strconv.ParseFloat(strings.TrimSpace(point.Altitude), 64)
				if when.IsZero() || err != nil || !(altitude >= -500 && altitude <= 9000) {
					endSegment()
					continue
				}
				if !previousTime.IsZero() {
					elapsed := when.Sub(previousTime)
					change := math.Abs(altitude - altitudes[len(altitudes)-1])
					if elapsed == 0 && change == 0 {
						continue
					}
					if elapsed <= 0 || elapsed > tcxAltitudeGap ||
						change > tcxAltitudeJumpSlack+tcxMaxVerticalSpeed*elapsed.Seconds() {
						endSegment()
					}
				}
				altitudes = append(altitudes, altitude)
				previousTime = when
			}
		}
	}
	endSegment()
	if !measured {
		return nil
	}
	return rounded(total)
}

func climbInSegment(altitudes []float64) float64 {
	var total float64
	low := altitudeEndpoint(altitudes[0], altitudes[1], altitudes[2])
	high := low
	climbing := false
	last := len(altitudes) - 1
	for index := 1; index <= last; index++ {
		altitude := altitudes[index]
		if index == last {
			altitude = altitudeEndpoint(altitude, altitudes[last-1], altitudes[last-2])
		} else {
			// Use the three-sample median to reject an isolated spike or dip.
			before, after := altitudes[index-1], altitudes[index+1]
			altitude = max(min(before, altitude), min(max(before, altitude), after))
		}
		if !climbing {
			low = min(low, altitude)
			if altitude-low >= tcxAltitudeNoise {
				high, climbing = altitude, true
			}
		} else {
			high = max(high, altitude)
			if high-altitude >= tcxAltitudeNoise {
				total += high - low
				low, climbing = altitude, false
			}
		}
	}
	if climbing {
		total += high - low
	}
	return total
}

func altitudeEndpoint(endpoint, neighbour, next float64) float64 {
	if math.Abs(endpoint-neighbour) > tcxAltitudeJumpSlack && math.Abs(neighbour-next) < tcxAltitudeNoise {
		return neighbour
	}
	return endpoint
}
