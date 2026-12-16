package relay

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

type point [2]float64

type city struct {
	Name      string  `json:"name"`
	NameEn    string  `json:"nameEn,omitempty"`
	Longitude float64 `json:"longitude"`
	Latitude  float64 `json:"latitude"`
}

type activity struct {
	ID              string         `json:"id"`
	Kind            string         `json:"kind"`
	Title           string         `json:"title"`
	Source          string         `json:"source,omitempty"`
	DeviceName      string         `json:"deviceName,omitempty"`
	Date            time.Time      `json:"date"`
	DistanceKM      float64        `json:"distanceKm"`
	DurationMinutes float64        `json:"durationMinutes"`
	Temperature     *float64       `json:"temperatureCelsius,omitempty"`
	Humidity        *float64       `json:"humidityPercent,omitempty"`
	AirQualityIndex *float64       `json:"airQualityIndex,omitempty"`
	AscentMeters    *float64       `json:"ascentMeters,omitempty"`
	AscentEstimated bool           `json:"ascentEstimated,omitempty"`
	City            *city          `json:"city,omitempty"`
	Place           string         `json:"place,omitempty"`
	PlaceEn         string         `json:"placeEn,omitempty"`
	BestEfforts     map[string]int `json:"bestEfforts,omitempty"`
	Race            *activityRace  `json:"race,omitempty"`
	Route           []point        `json:"route"`

	measurements activityMeasurements
}

type activityMeasurements struct {
	distanceKM      float64
	durationSeconds float64
}

type quantity struct {
	Value *float64 `json:"qty"`
	Units string   `json:"units"`
}

type split struct {
	Target quantity `json:"targetDistance"`
	Items  []struct {
		Metrics struct {
			Distance quantity `json:"distance"`
		} `json:"metrics"`
		ElapsedTime float64 `json:"elapsedDuration"`
	} `json:"items"`
}

type coordinate struct {
	Longitude *float64 `json:"longitude"`
	Latitude  *float64 `json:"latitude"`
}

type workout struct {
	ID              string                     `json:"id"`
	Name            string                     `json:"name"`
	Start           string                     `json:"start"`
	Indoor          bool                       `json:"isIndoor"`
	Distance        quantity                   `json:"distance"`
	Duration        float64                    `json:"duration"`
	Temperature     quantity                   `json:"temperature"`
	Humidity        quantity                   `json:"humidity"`
	Elevation       quantity                   `json:"elevationUp"`
	AirQualityIndex json.RawMessage            `json:"airQualityIndex"`
	AirQuality      json.RawMessage            `json:"airQuality"`
	AQI             json.RawMessage            `json:"aqi"`
	Metadata        map[string]json.RawMessage `json:"metadata"`
	Route           []coordinate               `json:"route"`
	City            json.RawMessage            `json:"city"`
	Place           string                     `json:"place"`
	PlaceEn         string                     `json:"placeEn"`
	Splits          []split                    `json:"splits"`
}

var workoutKinds = map[string]string{
	"Running": "run", "Outdoor Run": "run", "跑步": "run", "户外 跑步": "run",
	"Indoor Run": "treadmill", "Indoor Running": "treadmill", "Treadmill Run": "treadmill",
	"Treadmill Running": "treadmill", "室内 跑步": "treadmill", "室内跑步": "treadmill", "跑步机": "treadmill",
	"Hiking": "hike", "Hike": "hike", "Outdoor Hike": "hike", "徒步": "hike",
	"户外 徒步": "hike", "登山": "hike", "健行": "hike",
	"Walking": "walk", "Outdoor Walk": "walk", "户外 步行": "walk", "户外步行": "walk",
	"Indoor Walk": "indoor_walk", "Indoor Walking": "indoor_walk", "室内 步行": "indoor_walk", "室内步行": "indoor_walk",
	"Cycling": "ride", "Outdoor Cycling": "ride", "Outdoor Cycle": "ride", "Outdoor Bike Ride": "ride",
	"骑行": "ride", "户外骑行": "ride", "户外 骑行": "ride", "户外单车": "ride", "户外单车运动": "ride",
	"Volleyball": "volleyball", "排球": "volleyball",
	"Swimming": "swim", "Pool Swim": "swim", "Open Water Swim": "swim", "游泳": "swim",
	"Traditional Strength Training": "strength", "传统力量训练": "strength",
	"Yoga": "yoga", "瑜伽": "yoga", "Elliptical": "elliptical", "椭圆机": "elliptical",
	"Stair Climbing": "stair", "Stair Stepper": "stair", "爬楼机": "stair", "踏步机": "stair",
}

var distanceUnits = map[string]float64{"m": 0.001, "km": 1, "mi": 1.609344}
var elevationUnits = map[string]float64{"m": 1, "ft": 0.3048}

func workoutPayload(body []byte) (json.RawMessage, error) {
	var document struct {
		Data *struct {
			Workouts json.RawMessage `json:"workouts"`
		} `json:"data"`
		Workouts json.RawMessage `json:"workouts"`
	}
	if err := json.Unmarshal(body, &document); err != nil {
		return nil, err
	}
	raw := document.Workouts
	if document.Data != nil && len(document.Data.Workouts) != 0 {
		raw = document.Data.Workouts
	}
	if len(raw) == 0 || raw[0] != '[' {
		return nil, errors.New("expected a Workouts JSON array")
	}
	return raw, nil
}

func parseWorkouts(body []byte) ([]activity, error) {
	raw, err := workoutPayload(body)
	if err != nil {
		return nil, err
	}
	var records []json.RawMessage
	if err := json.Unmarshal(raw, &records); err != nil {
		return nil, err
	}
	activities := make([]activity, 0, len(records))
	for _, record := range records {
		var source workout
		if err := json.Unmarshal(record, &source); err != nil {
			continue
		}
		if item, valid := source.normalize(); valid {
			activities = append(activities, item)
		}
	}
	return activities, nil
}

func (source workout) normalize() (activity, bool) {
	name := strings.TrimSpace(source.Name)
	kind := workoutKinds[name]
	if source.Indoor {
		switch {
		case kind == "run":
			kind = "treadmill"
		case kind == "walk":
			kind = "indoor_walk"
		case kind == "ride":
			return activity{}, false
		}
	}
	id := strings.TrimSpace(source.ID)
	date := parseDate(source.Start)
	if id == "" || kind == "" || date.IsZero() || source.Duration <= 0 {
		return activity{}, false
	}
	distance, _ := source.Distance.convert(distanceUnits)
	track := isTrackKind(kind)
	if isFootTrackKind(kind) && distance <= 0 {
		return activity{}, false
	}
	result := activity{
		ID: id, Kind: kind, Title: name, Source: "health", Date: date,
		DurationMinutes: math.Round(source.Duration / 60),
		Route:           []point{},
		Temperature:     source.temperature(),
		AirQualityIndex: source.airQuality(),
		Place:           strings.TrimSpace(source.Place),
		PlaceEn:         strings.TrimSpace(source.PlaceEn),
		measurements:    activityMeasurements{distanceKM: distance, durationSeconds: source.Duration},
	}
	if humidity, ok := source.Humidity.convert(map[string]float64{"%": 1}); ok {
		result.Humidity = rounded(humidity)
	}
	if elevation, ok := source.Elevation.convert(elevationUnits); ok {
		result.AscentMeters = rounded(elevation)
	}
	switch kind {
	case "run":
		result.BestEfforts = bestEfforts(source.Splits)
	case "ride":
		result.DurationMinutes = source.Duration / 60
	}
	if track || kind == "swim" || kind == "indoor_walk" || kind == "treadmill" {
		if distance < math.MaxFloat64/10000 {
			distance = math.Round(distance*10000) / 10000
		}
		result.DistanceKM = distance
	}
	if track {
		for _, location := range source.Route {
			if p, ok := location.point(); ok {
				result.Route = append(result.Route, p)
			}
		}
	}
	result.City = workoutCity(source.City, result.Route)
	return result, true
}

func isTrackKind(kind string) bool {
	return kind == "ride" || isFootTrackKind(kind)
}

func isFootTrackKind(kind string) bool {
	return kind == "run" || kind == "walk" || kind == "hike"
}

func parseDate(input string) time.Time {
	for _, layout := range []string{
		time.RFC3339Nano, "2006-01-02 15:04:05 -0700", "2006-01-02 15:04:05 -07:00",
		"2006-01-02 15:04:05", "2006-01-02T15:04:05",
	} {
		if date, err := time.Parse(layout, input); err == nil {
			return date.UTC()
		}
	}
	return time.Time{}
}

func (q quantity) convert(units map[string]float64) (float64, bool) {
	factor, ok := units[q.Units]
	if !ok || q.Value == nil {
		return 0, false
	}
	result := *q.Value * factor
	if result < 0 || math.IsInf(result, 0) {
		return 0, false
	}
	return result, true
}

func rounded(value float64) *float64 {
	result := math.Round(value)
	return &result
}

func (source workout) temperature() *float64 {
	if source.Temperature.Value == nil {
		return nil
	}
	value := *source.Temperature.Value
	switch source.Temperature.Units {
	case "degC":
		return rounded(value)
	case "degF":
		return rounded((value - 32) / 9 * 5)
	default:
		return nil
	}
}

func (source workout) airQuality() *float64 {
	for _, raw := range []json.RawMessage{source.AirQualityIndex, source.AirQuality, source.AQI, source.Metadata["HKAirQualityIndex"]} {
		if len(raw) == 0 {
			continue
		}
		if raw[0] == '{' {
			var field struct {
				Value json.RawMessage `json:"qty"`
			}
			if json.Unmarshal(raw, &field) != nil {
				continue
			}
			raw = field.Value
		}
		value, err := strconv.ParseFloat(string(bytes.Trim(raw, `"`)), 64)
		if err == nil && value >= 0 && value <= 500 {
			return rounded(value)
		}
	}
	return nil
}

func (location coordinate) point() (point, bool) {
	if location.Longitude == nil || location.Latitude == nil {
		return point{}, false
	}
	longitude, latitude := *location.Longitude, *location.Latitude
	return point{longitude, latitude}, longitude >= -180 && longitude <= 180 && latitude >= -90 && latitude <= 90
}

var cityRegions = []struct {
	city
	west, south, east, north float64
}{
	{city{Name: "深圳", NameEn: "Shenzhen", Longitude: 114.06, Latitude: 22.55}, 113.74, 22.43, 114.65, 22.86},
	{city{Name: "香港", NameEn: "Hong Kong", Longitude: 114.17, Latitude: 22.3}, 113.83, 22.14, 114.43, 22.42},
	{city{Name: "广州", NameEn: "Guangzhou", Longitude: 113.26, Latitude: 23.13}, 112.85, 22.55, 114.07, 23.55},
	{city{Name: "杭州", NameEn: "Hangzhou", Longitude: 120.15, Latitude: 30.27}, 119.32, 29.85, 120.8, 30.86},
	{city{Name: "上海", NameEn: "Shanghai", Longitude: 121.47, Latitude: 31.23}, 120.85, 30.65, 122.1, 31.88},
	{city{Name: "北京", NameEn: "Beijing", Longitude: 116.4, Latitude: 39.9}, 115.4, 39.4, 117.6, 41.1},
	{city{Name: "成都", NameEn: "Chengdu", Longitude: 104.07, Latitude: 30.67}, 103.3, 30.2, 104.9, 31.5},
}

func workoutCity(raw json.RawMessage, route []point) *city {
	var location struct {
		coordinate
		Name   string `json:"name"`
		NameEn string `json:"nameEn"`
	}
	if len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, &location) == nil {
		p, valid := location.point()
		if name := strings.TrimSpace(location.Name); valid && name != "" {
			return &city{Name: name, NameEn: strings.TrimSpace(location.NameEn), Longitude: p[0], Latitude: p[1]}
		}
	}
	if len(route) == 0 {
		return nil
	}
	midpoint := route[len(route)/2]
	var label string
	if json.Unmarshal(raw, &label) == nil && strings.TrimSpace(label) != "" {
		return &city{Name: strings.TrimSpace(label), Longitude: midpoint[0], Latitude: midpoint[1]}
	}
	for _, region := range cityRegions {
		if midpoint[0] >= region.west && midpoint[0] <= region.east &&
			midpoint[1] >= region.south && midpoint[1] <= region.north {
			return &region.city
		}
	}
	return nil
}

type effortPoint struct {
	distance, seconds float64
}

func bestEfforts(splits []split) map[string]int {
	index := slices.IndexFunc(splits, func(s split) bool {
		return s.Target.Units == "km" && s.Target.Value != nil && *s.Target.Value == 1 && len(s.Items) != 0
	})
	if index < 0 {
		return nil
	}
	points := []effortPoint{{}}
	for _, item := range splits[index].Items {
		distance, valid := item.Metrics.Distance.convert(distanceUnits)
		if !valid || distance <= 0 || item.ElapsedTime <= 0 {
			return nil
		}
		prev := points[len(points)-1]
		next := effortPoint{prev.distance + distance, prev.seconds + item.ElapsedTime}
		if math.IsInf(next.distance, 0) || math.IsInf(next.seconds, 0) || next.distance <= prev.distance {
			return nil
		}
		points = append(points, next)
	}
	result := make(map[string]int)
	collectFastestEfforts(result, points, math.Inf(1))
	return result
}

var runningEffortTargets = [...]struct {
	key      string
	distance float64
}{{"5k", 5}, {"10k", 10}, {"half", 21.0975}, {"full", 42.195}}

func collectFastestEfforts(result map[string]int, points []effortPoint, reportedKM float64) {
	total := points[len(points)-1].distance
	for _, target := range runningEffortTargets {
		if total+0.001 < target.distance || reportedKM < target.distance {
			continue
		}
		minimum := math.Inf(1)
		lastStart := max(0, total-target.distance)
		for _, p := range points {
			for _, start := range []float64{p.distance, p.distance - target.distance} {
				start = max(0, min(lastStart, start))
				duration := effortTime(points, start+target.distance, false) - effortTime(points, start, true)
				minimum = min(minimum, duration)
			}
		}
		if rounded := math.Round(minimum); rounded > 0 && rounded < float64(math.MaxInt) {
			value := int(rounded)
			if previous := result[target.key]; previous == 0 || value < previous {
				result[target.key] = value
			}
		}
	}
}

// Leave at the end of a stop and arrive at its beginning. Stops strictly
// inside the measured effort still count toward elapsed time.
func effortTime(points []effortPoint, distance float64, leaving bool) float64 {
	index := sort.Search(len(points), func(i int) bool {
		if leaving {
			return points[i].distance > distance
		}
		return points[i].distance >= distance
	})
	if leaving && index > 0 && points[index-1].distance == distance {
		return points[index-1].seconds
	}
	switch index {
	case 0:
		return 0
	case len(points):
		return points[len(points)-1].seconds
	default:
		start, end := points[index-1], points[index]
		fraction := (distance - start.distance) / (end.distance - start.distance)
		return start.seconds + (end.seconds-start.seconds)*fraction
	}
}
