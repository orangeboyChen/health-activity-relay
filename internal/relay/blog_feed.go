package relay

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"time"
)

var blogActivityZone = time.FixedZone("Asia/Shanghai", 8*60*60)

type blogCity struct {
	Name string `json:"name"`
}

type blogActivity struct {
	ID              string         `json:"id"`
	Date            string         `json:"date"`
	DayOrder        int            `json:"dayOrder"`
	Kind            string         `json:"kind"`
	Title           string         `json:"title,omitempty"`
	Source          string         `json:"source,omitempty"`
	DeviceName      string         `json:"deviceName,omitempty"`
	DistanceKM      float64        `json:"distanceKm"`
	DurationMinutes float64        `json:"durationMinutes"`
	Temperature     *float64       `json:"temperatureCelsius,omitempty"`
	Humidity        *float64       `json:"humidityPercent,omitempty"`
	AirQualityIndex *float64       `json:"airQualityIndex,omitempty"`
	AscentMeters    *float64       `json:"ascentMeters,omitempty"`
	City            *blogCity      `json:"city,omitempty"`
	Place           string         `json:"place,omitempty"`
	BestEfforts     map[string]int `json:"bestEfforts,omitempty"`
	Race            *activityRace  `json:"race,omitempty"`
	Route           []point        `json:"route"`
}

type blogFeed struct {
	Activities []blogActivity `json:"activities"`
}

func blogActivityID(key []byte, id string) string {
	// The publishing client only has the read token, so it cannot recover
	// a timestamp by guessing IDs and recalculating the digest.
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte("relay-blog-activity-id\x00"))
	mac.Write([]byte(id))
	return "activity-" + hex.EncodeToString(mac.Sum(nil)[:16])
}

func blogFeedJSON(body []byte, key []byte) ([]byte, error) {
	var private activityFeed
	if err := json.Unmarshal(body, &private); err != nil {
		return nil, err
	}
	public := blogFeed{Activities: make([]blogActivity, len(private.Activities))}
	days := make(map[string]int)
	// Both stores supply newest first. Number each local day from earliest
	// to latest, retaining the existing deterministic order for ties.
	for index := len(private.Activities) - 1; index >= 0; index-- {
		item := private.Activities[index]
		day := item.Date.In(blogActivityZone).Format(time.DateOnly)
		days[day]++
		result := blogActivity{
			ID: blogActivityID(key, item.ID), Date: day, DayOrder: days[day],
			Kind: item.Kind, Source: item.Source,
			DistanceKM: item.DistanceKM, DurationMinutes: item.DurationMinutes,
			Temperature: item.Temperature, Humidity: item.Humidity, AirQualityIndex: item.AirQualityIndex,
			Place: item.Place, Race: item.Race, Route: item.Route,
		}
		if item.Kind == "hike" {
			result.AscentMeters = item.AscentMeters
		}
		if item.Source == "zepp" || item.Source == "xiaomi" {
			result.DeviceName = item.DeviceName
		}
		if item.City != nil {
			result.City = &blogCity{Name: item.City.Name}
		}
		// The blog derives activity names from the kind and route. It only
		// needs these fixed Zepp workout titles for its sport labels.
		if item.Source == "zepp" && (item.Title == "Workout" || item.Title == "Tennis") {
			result.Title = item.Title
		}
		if item.Kind == "run" && len(item.BestEfforts) > 0 {
			result.BestEfforts = map[string]int{}
			for _, distance := range []string{"5k", "10k", "half", "full"} {
				if seconds := item.BestEfforts[distance]; seconds > 0 {
					result.BestEfforts[distance] = seconds
				}
			}
		}
		public.Activities[index] = result
	}
	return json.Marshal(public)
}
