package relay

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type trainingSplit struct {
	TargetDistance  *float64 `json:"target_distance_m,omitempty"`
	Distance        *float64 `json:"distance_m"`
	ActiveSeconds   *float64 `json:"active_s"`
	ElapsedSeconds  *float64 `json:"elapsed_s"`
	ReportedSeconds *float64 `json:"reported_s,omitempty"`
	AvgHeartRate    *float64 `json:"avg_heart_rate_bpm"`
	MaxHeartRate    *float64 `json:"max_heart_rate_bpm"`
}

type trainingPosition struct {
	Elapsed            float64  `json:"elapsed_s"`
	Distance           *float64 `json:"distance_m"`
	Altitude           *float64 `json:"altitude_m"`
	AltitudeAccuracy   *float64 `json:"vertical_accuracy_m,omitempty"`
	Latitude           *float64 `json:"latitude,omitempty"`
	Longitude          *float64 `json:"longitude,omitempty"`
	HorizontalAccuracy *float64 `json:"horizontal_accuracy_m,omitempty"`
}

type trainingHeartRate struct {
	Elapsed  float64  `json:"elapsed_s"`
	Distance *float64 `json:"distance_m,omitempty"`
	Average  *float64 `json:"avg_bpm"`
	Minimum  *float64 `json:"min_bpm"`
	Maximum  *float64 `json:"max_bpm"`
}

type trainingPauseEvent struct {
	Kind    string  `json:"kind"`
	Elapsed float64 `json:"elapsed_s"`
}

type trainingOriginal struct {
	Source         string
	Start          time.Time
	ElapsedSeconds *float64
	AvgHeartRate   *float64
	MaxHeartRate   *float64
	Splits         []trainingSplit
	Positions      []trainingPosition
	HeartRate      []trainingHeartRate
	DistanceSource string
	PauseEvents    []trainingPauseEvent
}

type trainingSeries struct {
	Source           string              `json:"source"`
	Started          time.Time           `json:"started_at"`
	DistanceSource   string              `json:"distance_source,omitempty"`
	CoordinateSystem string              `json:"coordinate_system,omitempty" jsonschema:"Horizontal coordinate reference for GPS positions: wgs84 or unknown"`
	Positions        []trainingPosition  `json:"positions"`
	HeartRate        []trainingHeartRate `json:"heart_rate"`
	NextOffset       *int                `json:"next_offset,omitempty"`
}

func trainingPositive(value float64) *float64 {
	if positiveFinite(value) {
		return &value
	}
	return nil
}

func trainingMetric(value *float64) *float64 {
	if value != nil {
		return trainingPositive(*value)
	}
	return nil
}

func trainingTCXMetric(raw string) *float64 {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil {
		return nil
	}
	return trainingPositive(value)
}

func trainingAccuracy(value *float64) *float64 {
	if value != nil && *value >= 0 {
		return value
	}
	return nil
}

func trainingMetres(value quantity) *float64 {
	km, valid := value.convert(distanceUnits)
	if valid {
		return trainingPositive(km * 1000)
	}
	return nil
}

func parseTrainingOriginal(raw []byte, fileType string, link relaySourceRow) (trainingOriginal, error) {
	switch fileType {
	case "json":
		return parseHealthTraining(raw, link.SourceID)
	case "tcx":
		workouts, err := tcxDocument(raw)
		if err != nil {
			return trainingOriginal{}, err
		}
		for _, item := range workouts {
			id, source, _, _, start, err := item.identity(link.Source)
			if err != nil {
				return trainingOriginal{}, err
			}
			if id == link.SourceID && source == link.Source {
				return tcxTraining(item, source, start), nil
			}
		}
	}
	return trainingOriginal{}, errors.New("linked workout not found in its export")
}

type healthTrainingWorkout struct {
	Start        string   `json:"start"`
	End          string   `json:"end"`
	AvgHeartRate quantity `json:"avgHeartRate"`
	MaxHeartRate quantity `json:"maxHeartRate"`
	HeartRate    struct {
		Avg quantity `json:"avg"`
		Max quantity `json:"max"`
	} `json:"heartRate"`
	Route []struct {
		coordinate
		Timestamp          string   `json:"timestamp"`
		Altitude           *float64 `json:"altitude"`
		VerticalAccuracy   *float64 `json:"verticalAccuracy"`
		HorizontalAccuracy *float64 `json:"horizontalAccuracy"`
	} `json:"route"`
	HeartRateData []struct {
		Date string   `json:"date"`
		Avg  *float64 `json:"Avg"`
		Min  *float64 `json:"Min"`
		Max  *float64 `json:"Max"`
	} `json:"heartRateData"`
	Events []struct {
		Type  string `json:"type"`
		Start string `json:"start"`
	} `json:"events"`
	DistanceData []struct {
		quantity
		Date string `json:"date"`
	} `json:"walkingAndRunningDistance"`
	Splits []struct {
		Target quantity `json:"targetDistance"`
		Items  []struct {
			Elapsed float64 `json:"elapsedDuration"`
			Active  float64 `json:"activeDuration"`
			Metrics struct {
				Distance     quantity `json:"distance"`
				HeartAverage quantity `json:"heartRateAverage"`
				HeartMaximum quantity `json:"heartRateMaximum"`
			} `json:"metrics"`
		} `json:"items"`
	} `json:"splits"`
}

func parseHealthTraining(raw []byte, id string) (trainingOriginal, error) {
	workouts, err := workoutPayload(raw)
	if err != nil {
		return trainingOriginal{}, err
	}
	var records []json.RawMessage
	if err := json.Unmarshal(workouts, &records); err != nil {
		return trainingOriginal{}, err
	}
	for _, record := range records {
		var header struct {
			ID string `json:"id"`
		}
		if json.Unmarshal(record, &header) != nil || strings.TrimSpace(header.ID) != id {
			continue
		}
		var workout healthTrainingWorkout
		if err := json.Unmarshal(record, &workout); err != nil {
			return trainingOriginal{}, err
		}
		return workout.training(), nil
	}
	return trainingOriginal{}, errors.New("linked workout not found in its export")
}

func (item healthTrainingWorkout) training() trainingOriginal {
	start := parseDate(item.Start)
	data := trainingOriginal{Source: "health", Start: start}
	if end := parseDate(item.End); !start.IsZero() && !end.IsZero() {
		data.ElapsedSeconds = trainingPositive(end.Sub(start).Seconds())
	}
	data.AvgHeartRate = trainingMetric(item.AvgHeartRate.Value)
	data.MaxHeartRate = trainingMetric(item.MaxHeartRate.Value)
	if data.AvgHeartRate == nil {
		data.AvgHeartRate = trainingMetric(item.HeartRate.Avg.Value)
	}
	if data.MaxHeartRate == nil {
		data.MaxHeartRate = trainingMetric(item.HeartRate.Max.Value)
	}
	for _, event := range item.Events {
		switch event.Type {
		case "pause", "resume", "motionPaused", "motionResumed":
			if elapsed, valid := trainingElapsed(start, event.Start); valid {
				data.PauseEvents = append(data.PauseEvents, trainingPauseEvent{Kind: event.Type, Elapsed: elapsed})
			}
		}
	}
	for _, split := range item.Splits {
		for _, lap := range split.Items {
			data.Splits = append(data.Splits, trainingSplit{
				TargetDistance: trainingMetres(split.Target), Distance: trainingMetres(lap.Metrics.Distance),
				ElapsedSeconds: trainingPositive(lap.Elapsed), ActiveSeconds: trainingPositive(lap.Active),
				AvgHeartRate: trainingMetric(lap.Metrics.HeartAverage.Value), MaxHeartRate: trainingMetric(lap.Metrics.HeartMaximum.Value),
			})
		}
	}
	for _, p := range item.Route {
		if elapsed, valid := trainingElapsed(start, p.Timestamp); valid {
			position := trainingPosition{
				Elapsed: elapsed, Altitude: p.Altitude, AltitudeAccuracy: trainingAccuracy(p.VerticalAccuracy),
				HorizontalAccuracy: trainingAccuracy(p.HorizontalAccuracy),
			}
			position.setGPS(p.coordinate)
			data.Positions = append(data.Positions, position)
		}
	}
	for _, sample := range item.HeartRateData {
		if elapsed, valid := trainingElapsed(start, sample.Date); valid {
			hr := trainingHeartRate{Elapsed: elapsed, Average: trainingMetric(sample.Avg), Minimum: trainingMetric(sample.Min), Maximum: trainingMetric(sample.Max)}
			if hr.Average != nil || hr.Minimum != nil || hr.Maximum != nil {
				data.HeartRate = append(data.HeartRate, hr)
			}
		}
	}
	if item.addDistanceSamples(&data) {
		data.DistanceSource = "device"
	}
	data.orderSamples()
	if data.DistanceSource == "" && data.gpsDistance() {
		data.DistanceSource = "gps_estimate"
	}
	return data
}

// The Health Auto Export distance series contains distance increments by clock
// second. Keep increments with no matching location as distance-only samples.
func (item healthTrainingWorkout) addDistanceSamples(data *trainingOriginal) bool {
	deltas := make(map[float64]float64)
	for _, sample := range item.DistanceData {
		elapsed, valid := trainingElapsed(data.Start, sample.Date)
		if km, ok := sample.quantity.convert(distanceUnits); valid && ok {
			deltas[elapsed] += km * 1000
		}
	}
	if len(deltas) == 0 {
		return false
	}
	times := make([]float64, 0, len(deltas))
	for elapsed := range deltas {
		times = append(times, elapsed)
	}
	slices.Sort(times)
	total := 0.0
	distances := make(map[float64]float64, len(times))
	for _, elapsed := range times {
		total += deltas[elapsed]
		distances[elapsed] = total
	}
	if total <= 0 {
		return false
	}
	matched := make(map[float64]bool, len(data.Positions))
	for i := range data.Positions {
		p := &data.Positions[i]
		if distance, ok := distances[p.Elapsed]; ok {
			p.Distance = &distance
			matched[p.Elapsed] = true
		}
	}
	for _, elapsed := range times {
		if !matched[elapsed] {
			distance := distances[elapsed]
			data.Positions = append(data.Positions, trainingPosition{Elapsed: elapsed, Distance: &distance})
		}
	}
	return true
}

func trainingElapsed(start time.Time, raw string) (float64, bool) {
	at := parseDate(strings.TrimSpace(raw))
	return at.Sub(start).Seconds(), !at.IsZero() && !start.IsZero() && !at.Before(start)
}

func (p *trainingPosition) setGPS(coords coordinate) {
	if _, valid := coords.point(); valid {
		p.Latitude, p.Longitude = coords.Latitude, coords.Longitude
	}
}

func (data *trainingOriginal) orderSamples() {
	slices.SortStableFunc(data.Positions, func(a, b trainingPosition) int {
		return cmp.Compare(a.Elapsed, b.Elapsed)
	})
	slices.SortStableFunc(data.HeartRate, func(a, b trainingHeartRate) int {
		return cmp.Compare(a.Elapsed, b.Elapsed)
	})
}

func (data *trainingOriginal) gpsDistance() bool {
	var previous *trainingPosition
	var total float64
	for i := range data.Positions {
		p := &data.Positions[i]
		if p.Latitude == nil {
			continue
		}
		if previous != nil {
			gap := p.Elapsed - previous.Elapsed
			a := point{*previous.Longitude, *previous.Latitude}
			b := point{*p.Longitude, *p.Latitude}
			if gap > 0 && gap <= 15 {
				total += tcxGPSMetres(a, b)
			}
		}
		value := total
		p.Distance = &value
		previous = p
	}
	return previous != nil
}

func tcxTraining(item tcxWorkout, source string, start time.Time) trainingOriginal {
	data := trainingOriginal{Source: source, Start: start}
	var sum, duration, totalDuration, maximum, priorDistance, floor float64
	hasDeviceDistance := false
	for _, lap := range item.Laps {
		totalDuration += lap.Seconds
		data.Splits = append(data.Splits, trainingSplit{
			Distance: trainingPositive(lap.Distance), ReportedSeconds: trainingPositive(lap.Seconds),
			AvgHeartRate: trainingTCXMetric(lap.AverageHeartRate), MaxHeartRate: trainingTCXMetric(lap.MaximumHeartRate),
		})
		if hr := trainingTCXMetric(lap.AverageHeartRate); hr != nil && lap.Seconds > 0 {
			sum += *hr * lap.Seconds
			duration += lap.Seconds
		}
		if hr := trainingTCXMetric(lap.MaximumHeartRate); hr != nil {
			maximum = max(maximum, *hr)
		}
		var offset float64
		first := true
		for _, track := range lap.Tracks {
			for _, tp := range track.Points {
				elapsed, valid := trainingElapsed(start, tp.Time)
				if !valid {
					continue
				}
				pos := trainingPosition{Elapsed: elapsed}
				pos.setGPS(coordinate{Longitude: tp.Position.Longitude, Latitude: tp.Position.Latitude})
				if altitude, err := strconv.ParseFloat(strings.TrimSpace(tp.Altitude), 64); err == nil && !math.IsInf(altitude, 0) && !math.IsNaN(altitude) {
					pos.Altitude = &altitude
				}
				if metres, err := strconv.ParseFloat(strings.TrimSpace(tp.Distance), 64); err == nil && (metres == 0 || positiveFinite(metres)) {
					if first && metres < floor {
						offset = priorDistance
					}
					first = false
					next := metres + offset
					if next >= floor {
						floor = next
						pos.Distance = &next
						hasDeviceDistance = hasDeviceDistance || next > 0
					}
				}
				if pos.Distance != nil || pos.Altitude != nil || pos.Latitude != nil {
					data.Positions = append(data.Positions, pos)
				}
				if hr := trainingTCXMetric(tp.HeartRate); hr != nil {
					data.HeartRate = append(data.HeartRate, trainingHeartRate{Elapsed: elapsed, Average: hr})
				}
			}
		}
		priorDistance += lap.Distance
	}
	if duration > 0 && duration == totalDuration {
		data.AvgHeartRate = trainingPositive(sum / duration)
	}
	data.MaxHeartRate = trainingPositive(maximum)
	data.orderSamples()
	if hasDeviceDistance {
		data.DistanceSource = "device"
	} else if data.gpsDistance() {
		data.DistanceSource = "gps_estimate"
	} else {
		for i := range data.Positions {
			data.Positions[i].Distance = nil
		}
	}
	return data
}

func (in trainingRange) validate() error {
	if in.Axis != "" && in.Axis != "elapsed_s" && in.Axis != "distance_m" ||
		!trainingBounds(in.From, in.To) || in.Step < 0 || in.Offset < 0 || in.Offset > math.MaxInt-trainingPageSize {
		return fmt.Errorf("%w: invalid series range, axis, step, or offset", errTrainingArgument)
	}
	return nil
}

func (data trainingOriginal) series(in trainingRange) trainingSeries {
	series := trainingSeries{Source: data.Source, Started: data.Start, DistanceSource: data.DistanceSource}
	positions := selectTrainingSamples(data.Positions, in, func(p trainingPosition) (float64, *float64) {
		return p.Elapsed, p.Distance
	})
	hr := data.HeartRate
	if in.Axis == "distance_m" {
		hr = slices.Clone(data.HeartRate)
		positionsWithDistance := make([]trainingPosition, 0, len(data.Positions))
		for _, p := range data.Positions {
			if p.Distance != nil {
				positionsWithDistance = append(positionsWithDistance, p)
			}
		}
		for i := range hr {
			hr[i].Distance = distanceAtTime(positionsWithDistance, hr[i].Elapsed)
		}
	}
	heart := selectTrainingSamples(hr, in, func(h trainingHeartRate) (float64, *float64) {
		return h.Elapsed, h.Distance
	})
	series.Positions = append([]trainingPosition{}, samplePage(positions, in.Offset)...)
	series.HeartRate = append([]trainingHeartRate{}, samplePage(heart, in.Offset)...)
	if !in.IncludeGPS {
		for i := range series.Positions {
			series.Positions[i].Latitude, series.Positions[i].Longitude, series.Positions[i].HorizontalAccuracy = nil, nil, nil
		}
	} else if slices.ContainsFunc(series.Positions, func(p trainingPosition) bool { return p.Latitude != nil }) {
		series.CoordinateSystem = "unknown"
		if data.Source == "health" {
			// Health Auto Export reads HealthKit routes, whose CLLocation
			// coordinates use the WGS 84 reference frame.
			series.CoordinateSystem = "wgs84"
		}
	}
	if next := in.Offset + trainingPageSize; next < max(len(positions), len(heart)) {
		series.NextOffset = &next
	}
	return series
}

func samplePage[T any](items []T, offset int) []T {
	return items[min(offset, len(items)):min(offset+trainingPageSize, len(items))]
}

func selectTrainingSamples[T any](items []T, in trainingRange, coordinates func(T) (float64, *float64)) []T {
	result := make([]T, 0, min(len(items), trainingPageSize))
	lastBucket := -1.0
	for _, item := range items {
		value, distance := coordinates(item)
		if in.Axis == "distance_m" {
			if distance == nil {
				continue
			}
			value = *distance
		}
		if value < in.From || (in.To != nil && value >= *in.To) {
			continue
		}
		if in.Step > 0 {
			bucket := math.Floor((value - in.From) / in.Step)
			if bucket == lastBucket {
				continue
			}
			lastBucket = bucket
		}
		result = append(result, item)
	}
	return result
}

func distanceAtTime(points []trainingPosition, elapsed float64) *float64 {
	i := sort.Search(len(points), func(i int) bool { return points[i].Elapsed >= elapsed })
	if i < len(points) && points[i].Elapsed == elapsed {
		return points[i].Distance
	}
	if i == 0 || i == len(points) || points[i].Elapsed-points[i-1].Elapsed > 10 {
		return nil
	}
	a, b := points[i-1], points[i]
	value := *a.Distance + (*b.Distance-*a.Distance)*(elapsed-a.Elapsed)/(b.Elapsed-a.Elapsed)
	return &value
}
