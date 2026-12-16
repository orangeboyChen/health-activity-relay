package relay

import (
	"encoding/xml"
	"maps"
	"strconv"
	"testing"
	"time"
)

var syntheticTCXStart = time.Date(2026, time.August, 2, 6, 0, 0, 0, time.UTC)

func timedTCX(laps []tcxLap, start time.Time, notes string) original {
	document := struct {
		XMLName  xml.Name     `xml:"TrainingCenterDatabase"`
		Activity []tcxWorkout `xml:"Activities>Activity"`
	}{Activity: []tcxWorkout{{ID: start.Format(time.RFC3339), Sport: "Running", Notes: notes, Laps: laps}}}
	data, err := xml.Marshal(document)
	if err != nil {
		panic(err)
	}
	return original{Name: "running.tcx", Type: "tcx", Data: data}
}

func metricTrack(start time.Time, steps int, stepMetres, slowSeconds, fastSeconds float64) []tcxTrackpoint {
	points := make([]tcxTrackpoint, steps+1)
	var elapsed time.Duration
	for i := range points {
		points[i] = tcxTrackpoint{Time: start.Add(elapsed).Format(time.RFC3339Nano), Distance: strconv.FormatFloat(float64(i)*stepMetres, 'f', 1, 64)}
		if i < 1000/int(stepMetres) {
			elapsed += time.Duration(slowSeconds * float64(time.Second))
		} else {
			elapsed += time.Duration(fastSeconds * float64(time.Second))
		}
	}
	return points
}

func gpsTrack(start time.Time, steps int, stepMetres float64, stepTime time.Duration) []tcxTrackpoint {
	const metresPerDegreeAtEquator = 111195.08
	points := metricTrack(start, steps, stepMetres, stepTime.Seconds(), stepTime.Seconds())
	for i := range points {
		longitude, latitude := float64(i)*stepMetres/metresPerDegreeAtEquator, 0.0
		points[i].Distance = ""
		points[i].Position.Longitude, points[i].Position.Latitude = &longitude, &latitude
	}
	return points
}

func TestTCXContiguousRunningEfforts(t *testing.T) {
	t.Run("generic measured track chooses fastest window", func(t *testing.T) {
		points := metricTrack(syntheticTCXStart, 220, 50, 18, 13.5)
		file := timedTCX([]tcxLap{{Distance: 11000, Seconds: 3060, Tracks: []tcxTrack{{Points: points}}}}, syntheticTCXStart, "")
		assertTCXEfforts(t, file, "tcx", map[string]int{"5k": 1350, "10k": 2700})
	})

	t.Run("Zepp GPS calibrates a complete trace to measured distance", func(t *testing.T) {
		points := gpsTrack(syntheticTCXStart, 100, 98, 28*time.Second)
		for i := range points {
			// Some converters write empty counters as zero rather than omitting them.
			points[i].Distance = "0"
		}
		file := timedTCX([]tcxLap{{Distance: 10000, Seconds: 2800, Tracks: []tcxTrack{{Points: points}}}}, syntheticTCXStart, "Source: Zepp Life cloud; sport type=1")
		assertTCXEfforts(t, file, "zepp", map[string]int{"5k": 1400, "10k": 2800})
	})

	t.Run("Xiaomi repeated lap boundaries preserve continuity across resets", func(t *testing.T) {
		var laps []tcxLap
		for i := range 10 {
			start := syntheticTCXStart.Add(time.Duration(i*300) * time.Second)
			points := metricTrack(start, 20, 50, 15, 15)
			if i%2 == 1 && i < 9 {
				// Some laps end with the next lap's first timed sample.
				points = points[:len(points)-1]
			}
			laps = append(laps, tcxLap{Start: start.Format(time.RFC3339), Distance: 1000, Seconds: 300, Tracks: []tcxTrack{{Points: points}}})
		}
		file := timedTCX(laps, syntheticTCXStart, "Source: Mi Fitness cloud; sport type=1")
		assertTCXEfforts(t, file, "xiaomi", map[string]int{"5k": 1500, "10k": 3000})
	})

	t.Run("GPS bridges missing or unusable individual measured distances", func(t *testing.T) {
		points := gpsTrack(syntheticTCXStart, 105, 100, 28*time.Second)
		for i := 20; i <= 53; i++ {
			points[i].Distance = strconv.Itoa(i * 100)
		}
		points[36].Distance = "unavailable"
		points[39].Distance = "65535"
		file := timedTCX([]tcxLap{{Distance: 10500, Seconds: 2940, Tracks: []tcxTrack{{Points: points}}}}, syntheticTCXStart, "Source: Mi Fitness cloud; sport type=5")
		assertTCXEfforts(t, file, "xiaomi", map[string]int{"5k": 1400, "10k": 2800})
	})

	t.Run("recorded pauses inside an effort count as elapsed time", func(t *testing.T) {
		points := metricTrack(syntheticTCXStart, 100, 50, 15, 15)
		stop := points[50]
		stopTime := parseDate(stop.Time).Add(70 * time.Second)
		stop.Time = stopTime.Format(time.RFC3339)
		for i := 51; i < len(points); i++ {
			points[i].Time = parseDate(points[i].Time).Add(70 * time.Second).Format(time.RFC3339)
		}
		points = append(append(points[:51:51], stop), points[51:]...)
		file := timedTCX([]tcxLap{{Distance: 5000, Seconds: 1500, Tracks: []tcxTrack{{Points: points}}}}, syntheticTCXStart, "")
		assertTCXEfforts(t, file, "tcx", map[string]int{"5k": 1570})
	})

	t.Run("marathon-length track calculates each eligible target", func(t *testing.T) {
		points := metricTrack(syntheticTCXStart, 844, 50, 12, 12)
		file := timedTCX([]tcxLap{{Distance: 42200, Seconds: 10128, Tracks: []tcxTrack{{Points: points}}}}, syntheticTCXStart, "")
		assertTCXEfforts(t, file, "tcx", map[string]int{"5k": 1200, "10k": 2400, "half": 5063, "full": 10127})
	})

	t.Run("distance cannot exceed the reported workout", func(t *testing.T) {
		points := metricTrack(syntheticTCXStart, 210, 50, 15, 15)
		file := timedTCX([]tcxLap{{Distance: 9950, Seconds: 3150, Tracks: []tcxTrack{{Points: points}}}}, syntheticTCXStart, "")
		assertTCXEfforts(t, file, "tcx", map[string]int{"5k": 1500})
	})
}

func TestTCXEffortsRequireContinuousSamples(t *testing.T) {
	for _, problem := range []string{"missing GPS time", "long interval", "GPS jump", "multiple track segments", "summary only"} {
		t.Run(problem, func(t *testing.T) {
			points := gpsTrack(syntheticTCXStart, 60, 100, 28*time.Second)
			lap := tcxLap{Distance: 6000, Seconds: 1680, Tracks: []tcxTrack{{Points: points}}}
			switch problem {
			case "missing GPS time":
				points[30].Time = ""
			case "long interval":
				for i := 31; i < len(points); i++ {
					points[i].Time = parseDate(points[i].Time).Add(time.Minute).Format(time.RFC3339)
				}
			case "GPS jump":
				jump := 2.0
				points[30].Position.Longitude = &jump
			case "multiple track segments":
				lap.Tracks = []tcxTrack{{Points: points[:31]}, {Points: points[31:]}}
			case "summary only":
				lap.Tracks = nil
			}
			assertTCXEfforts(t, timedTCX([]tcxLap{lap}, syntheticTCXStart, ""), "tcx", nil)
		})
	}
}

func TestEffortStartAndFinishExcludeStopsAtTheirBoundaries(t *testing.T) {
	points := []effortPoint{{0, 0}, {0, 30}, {4, 990}, {5, 1230}, {5, 1350}, {6, 1590}}
	efforts := make(map[string]int)
	collectFastestEfforts(efforts, points, 6)
	if efforts["5k"] != 1200 {
		t.Fatalf("starting or ending at a pause changed the effort: %v", efforts)
	}
}

func assertTCXEfforts(t *testing.T, file original, source string, want map[string]int) {
	t.Helper()
	parsed, err := parseTCX(file, "")
	if err != nil || len(parsed.Workouts) != 1 {
		t.Fatalf("parse returned %d activities: %v", len(parsed.Workouts), err)
	}
	item := parsed.Workouts[0].Item
	if item.Source != source || !maps.Equal(item.BestEfforts, want) {
		t.Fatalf("got %s efforts %v, want %s %v", item.Source, item.BestEfforts, source, want)
	}
}
