package relay

import (
	"cmp"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/orangeboyChen/health-activity-relay/internal/trainingmcp"
)

type trainingOriginal struct {
	Source         string
	Start          time.Time
	ElapsedSeconds *float64
	AvgHeartRate   *float64
	MaxHeartRate   *float64
	Splits         []trainingmcp.Split
	Segments       []trainingmcp.Split
	Recorded       *trainingmcp.RecordedMetrics
	Positions      []trainingmcp.Position
	HeartRate      []trainingmcp.HeartRate
	StepCounts     []trainingmcp.StepCount
	DistanceSource string
	PauseEvents    []trainingmcp.PauseEvent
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

func trainingNonnegative(value *float64) *float64 {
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

var trainingSpeedUnits = map[string]float64{"m/s": 1, "km/hr": 1.0 / 3.6, "km/h": 1.0 / 3.6, "mi/hr": 0.44704}
var trainingEnergyUnits = map[string]float64{"kJ": 1, "kcal": 4.184}

func trainingQuantity(value quantity, units map[string]float64) *float64 {
	if n, valid := value.convert(units); valid && n <= 1e100 {
		return &n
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
	Cadence      quantity `json:"stepCadence"`
	Speed        quantity `json:"speed"`
	Energy       quantity `json:"activeEnergyBurned"`
	Effort       quantity `json:"effortScore"`
	HeartRate    struct {
		Avg quantity `json:"avg"`
		Max quantity `json:"max"`
	} `json:"heartRate"`
	Route []struct {
		coordinate
		Timestamp          string   `json:"timestamp"`
		Altitude           *float64 `json:"altitude"`
		Speed              *float64 `json:"speed"`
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
	StepCounts []struct {
		quantity
		Date string `json:"date"`
	} `json:"stepCount"`
	Splits []struct {
		Target quantity                `json:"targetDistance"`
		Items  []healthTrainingSegment `json:"items"`
	} `json:"splits"`
	Segments []healthTrainingSegment `json:"segments"`
}

type healthTrainingSegment struct {
	Start   string  `json:"start"`
	End     string  `json:"end"`
	Elapsed float64 `json:"elapsedDuration"`
	Active  float64 `json:"activeDuration"`
	Metrics struct {
		Distance     quantity `json:"distance"`
		HeartAverage quantity `json:"heartRateAverage"`
		HeartMaximum quantity `json:"heartRateMaximum"`
		HeartMinimum quantity `json:"heartRateMinimum"`
		Speed        quantity `json:"speed"`
		Pace         quantity `json:"paceKilometre"`
		Energy       quantity `json:"activeEnergy"`
	} `json:"metrics"`
}

func (part healthTrainingSegment) training(start time.Time) trainingmcp.Split {
	m := part.Metrics
	result := trainingmcp.Split{
		Distance: trainingMetres(m.Distance), ElapsedSeconds: trainingPositive(part.Elapsed), ActiveSeconds: trainingPositive(part.Active),
		AvgHeartRate: trainingMetric(m.HeartAverage.Value), MaxHeartRate: trainingMetric(m.HeartMaximum.Value), MinHeartRate: trainingMetric(m.HeartMinimum.Value),
		Speed: trainingQuantity(m.Speed, trainingSpeedUnits), Energy: trainingQuantity(m.Energy, trainingEnergyUnits),
	}
	if m.Pace.Units == "s/km" {
		result.Pace = trainingMetric(m.Pace.Value)
	}
	if elapsed, valid := trainingElapsed(start, part.Start); valid {
		result.StartSeconds = &elapsed
	}
	if elapsed, valid := trainingElapsed(start, part.End); valid {
		result.EndSeconds = &elapsed
	}
	return result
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
				data.PauseEvents = append(data.PauseEvents, trainingmcp.PauseEvent{Kind: event.Type, Elapsed: elapsed})
			}
		}
	}
	for _, split := range item.Splits {
		target := trainingMetres(split.Target)
		for _, lap := range split.Items {
			entry := lap.training(start)
			entry.TargetDistance = target
			data.Splits = append(data.Splits, entry)
		}
	}
	for _, part := range item.Segments {
		data.Segments = append(data.Segments, part.training(start))
	}
	data.addStepSamples(item)
	for _, p := range item.Route {
		if elapsed, valid := trainingElapsed(start, p.Timestamp); valid {
			position := trainingmcp.Position{
				Elapsed: elapsed, Altitude: p.Altitude, AltitudeAccuracy: trainingNonnegative(p.VerticalAccuracy),
				HorizontalAccuracy: trainingNonnegative(p.HorizontalAccuracy), Speed: trainingNonnegative(p.Speed),
			}
			setTrainingGPS(&position, p.coordinate)
			data.Positions = append(data.Positions, position)
		}
	}
	for _, sample := range item.HeartRateData {
		if elapsed, valid := trainingElapsed(start, sample.Date); valid {
			hr := trainingmcp.HeartRate{Elapsed: elapsed, Average: trainingMetric(sample.Avg), Minimum: trainingMetric(sample.Min), Maximum: trainingMetric(sample.Max)}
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

func (data *trainingOriginal) addStepSamples(item healthTrainingWorkout) {
	recorded := trainingmcp.RecordedMetrics{
		Speed:  trainingQuantity(item.Speed, trainingSpeedUnits),
		Energy: trainingQuantity(item.Energy, trainingEnergyUnits),
	}
	if item.Cadence.Units == "count/min" || item.Cadence.Units == "steps/min" {
		recorded.Cadence = trainingMetric(item.Cadence.Value)
	}
	if item.Effort.Units == "appleEffortScore" && item.Effort.Value != nil && *item.Effort.Value >= 1 && *item.Effort.Value <= 10 {
		recorded.Effort = item.Effort.Value
	}
	total := 0.0
	for _, step := range item.StepCounts {
		elapsed, valid := trainingElapsed(data.Start, step.Date)
		if !valid || step.Units != "count" || step.Value == nil || *step.Value < 0 || *step.Value > 1e6 {
			continue
		}
		data.StepCounts = append(data.StepCounts, trainingmcp.StepCount{Elapsed: elapsed, Steps: *step.Value, SampleCount: 1})
		total += *step.Value
	}
	if len(data.StepCounts) > 0 {
		recorded.TotalSteps = &total
		slices.SortStableFunc(data.StepCounts, func(a, b trainingmcp.StepCount) int { return cmp.Compare(a.Elapsed, b.Elapsed) })
	}
	if recorded != (trainingmcp.RecordedMetrics{}) {
		data.Recorded = &recorded
	}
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
			data.Positions = append(data.Positions, trainingmcp.Position{Elapsed: elapsed, Distance: &distance})
		}
	}
	return true
}

func trainingElapsed(start time.Time, raw string) (float64, bool) {
	at := parseDate(strings.TrimSpace(raw))
	return at.Sub(start).Seconds(), !at.IsZero() && !start.IsZero() && !at.Before(start)
}

func setTrainingGPS(p *trainingmcp.Position, coords coordinate) {
	if _, valid := coords.point(); valid {
		p.Latitude, p.Longitude = coords.Latitude, coords.Longitude
	}
}

func (data *trainingOriginal) orderSamples() {
	slices.SortStableFunc(data.Positions, func(a, b trainingmcp.Position) int {
		return cmp.Compare(a.Elapsed, b.Elapsed)
	})
	slices.SortStableFunc(data.HeartRate, func(a, b trainingmcp.HeartRate) int {
		return cmp.Compare(a.Elapsed, b.Elapsed)
	})
}

func (data *trainingOriginal) gpsDistance() bool {
	var previous *trainingmcp.Position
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
	// The Zepp Life converter stores the recorded step rate in RunCadence.
	// Other TCX producers may encode stride cadence instead.
	provider, _ := item.provider()
	zeppCadence := provider == "zepp"
	var sum, duration, totalDuration, maximum, priorDistance, floor float64
	hasDeviceDistance := false
	for _, lap := range item.Laps {
		totalDuration += lap.Seconds
		data.Splits = append(data.Splits, trainingmcp.Split{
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
				pos := trainingmcp.Position{Elapsed: elapsed}
				if zeppCadence {
					pos.Cadence = trainingTCXMetric(tp.RunCadence)
				}
				setTrainingGPS(&pos, coordinate{Longitude: tp.Position.Longitude, Latitude: tp.Position.Latitude})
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
				if pos.Distance != nil || pos.Altitude != nil || pos.Latitude != nil || pos.Cadence != nil {
					data.Positions = append(data.Positions, pos)
				}
				if hr := trainingTCXMetric(tp.HeartRate); hr != nil {
					data.HeartRate = append(data.HeartRate, trainingmcp.HeartRate{Elapsed: elapsed, Average: hr})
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

func (data trainingOriginal) series(in trainingmcp.SeriesInput) trainingmcp.Series {
	return trainingmcp.SelectSeries(trainingmcp.Series{
		Source: data.Source, Started: data.Start, DistanceSource: data.DistanceSource,
		Positions: data.Positions, HeartRate: data.HeartRate, StepCounts: data.StepCounts,
	}, in)
}
