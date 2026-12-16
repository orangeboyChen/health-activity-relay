package relay

import (
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	// Longer intervals with movement do not have enough samples to time an effort
	// across them. A stationary interval can still contribute elapsed pause time.
	maxTCXMovementGap = 45 * time.Second
	maxTCXRunSpeed    = 12 // metres per second
	tcxDistanceError  = 0.10
)

type tcxEffortSample struct {
	when        time.Time
	position    point
	hasPosition bool
	metres      float64
	hasMetres   bool
}

func (tp tcxTrackpoint) effortSample() tcxEffortSample {
	position, hasPosition := (coordinate{Longitude: tp.Position.Longitude, Latitude: tp.Position.Latitude}).point()
	metres, err := strconv.ParseFloat(strings.TrimSpace(tp.Distance), 64)
	return tcxEffortSample{
		when: parseDate(strings.TrimSpace(tp.Time)), position: position, hasPosition: hasPosition,
		metres: metres, hasMetres: err == nil && (metres == 0 || positiveFinite(metres)),
	}
}

func tcxGPSMetres(a, b point) float64 {
	const rad = math.Pi / 180
	const earthRadius = 6371008.8
	lat1, lat2 := a[1]*rad, b[1]*rad
	dLat, dLon := math.Sin((lat2-lat1)/2), math.Sin((b[0]-a[0])*rad/2)
	h := dLat*dLat + math.Cos(lat1)*math.Cos(lat2)*dLon*dLon
	return 2 * earthRadius * math.Asin(math.Sqrt(min(1, max(0, h))))
}

func tcxMovement(a, b tcxEffortSample, priorLapMetres float64) (metres float64, gps bool, ok bool) {
	elapsed := b.when.Sub(a.when)
	if elapsed <= 0 {
		return 0, false, false
	}
	limit := elapsed.Seconds() * maxTCXRunSpeed
	hasGPS := a.hasPosition && b.hasPosition
	var gpsMetres float64
	if hasGPS {
		gpsMetres = tcxGPSMetres(a.position, b.position)
	}
	if a.hasMetres && b.hasMetres {
		metres = b.metres - a.metres
		if metres < 0 && priorLapMetres > 0 && a.metres <= priorLapMetres+1 {
			// Some exporters reset their point counter at the lap boundary.
			metres = max(0, priorLapMetres-a.metres) + b.metres
		}
		if metres >= 0 && metres <= limit {
			if elapsed > maxTCXMovementGap {
				if metres == 0 && (a.metres > 0 || b.metres > 0 || hasGPS) && (!hasGPS || gpsMetres <= 10) {
					return 0, false, true
				}
				return 0, false, false
			}
			if metres > 0 || b.metres > 0 || !hasGPS {
				return metres, false, true
			}
			// A zero-filled counter is not a measurement of a GPS movement.
		}
	}
	if hasGPS && gpsMetres <= limit && (elapsed <= maxTCXMovementGap || gpsMetres == 0) {
		return gpsMetres, true, true
	}
	return 0, false, false
}

func tcxSamePosition(a, b tcxEffortSample, priorLapMetres float64) bool {
	if a.hasPosition && b.hasPosition && a.position == b.position {
		return true
	}
	return a.hasMetres && b.hasMetres && (a.metres == b.metres ||
		(priorLapMetres > 0 && math.Abs(a.metres-priorLapMetres) <= 1 && b.metres == 0))
}

func tcxBestEfforts(laps []tcxLap, started time.Time, reportedMetres, reportedSeconds float64) map[string]int {
	if reportedMetres < 5000 {
		return nil
	}
	reportedKM := reportedMetres / 1000
	efforts := make(map[string]int)
	points := []effortPoint{{}}
	var first, previous tcxEffortSample
	var previousLap int
	continuous := true
	usedGPS, usedMeasuredDistance := false, false
	split := func() {
		collectFastestEfforts(efforts, points, reportedKM)
		points = points[:1]
		previous = tcxEffortSample{}
		continuous = false
	}
	for index, lap := range laps {
		if len(lap.Tracks) == 0 {
			split()
		}
		for trackIndex, track := range lap.Tracks {
			if trackIndex > 0 || len(track.Points) == 0 {
				split()
			}
			for _, item := range track.Points {
				sample := item.effortSample()
				if sample.when.IsZero() || (!sample.hasMetres && !sample.hasPosition) {
					split()
					continue
				}
				if first.when.IsZero() {
					first = sample
				}
				if !previous.when.IsZero() {
					var priorLapMetres float64
					if previousLap != index {
						priorLapMetres = laps[previousLap].Distance
					}
					if sample.when.Equal(previous.when) && tcxSamePosition(previous, sample, priorLapMetres) {
						// A sample may be repeated at the boundary between two laps.
						previous, previousLap = sample, index
						continue
					}
					metres, gps, ok := tcxMovement(previous, sample, priorLapMetres)
					if ok {
						last := points[len(points)-1]
						points = append(points, effortPoint{last.distance + metres/1000, last.seconds + sample.when.Sub(previous.when).Seconds()})
						usedGPS = usedGPS || (gps && metres > 0)
						usedMeasuredDistance = usedMeasuredDistance || (!gps && metres > 0)
					} else {
						split()
					}
				}
				previous, previousLap = sample, index
			}
		}
	}

	// Only calibrate a complete GPS trace close to the device's lap totals.
	// The original timestamps, including paused time, still define the effort.
	if continuous && usedGPS && !usedMeasuredDistance && first.when.Sub(started).Abs() <= maxTCXMovementGap &&
		previous.when.Sub(started).Seconds()+maxTCXMovementGap.Seconds() >= reportedSeconds {
		gpsKM := points[len(points)-1].distance
		if math.Abs(gpsKM-reportedKM) <= reportedKM*tcxDistanceError {
			for i := range points {
				points[i].distance = points[i].distance / gpsKM * reportedKM
			}
		}
	}
	collectFastestEfforts(efforts, points, reportedKM)
	if len(efforts) == 0 {
		return nil
	}
	return efforts
}
