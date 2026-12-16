package relay

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
)

const feedBoundaryWorkouts = `{"workouts":[
  {"id":"run-fast","name":"Running","start":"2026-04-01T00:00:54Z","duration":959,"distance":{"qty":2000.01,"units":"m"}},
  {"id":"run-pace-cutoff","name":"Running","start":"2026-04-01T00:00:53Z","duration":1020,"distance":{"qty":2.125,"units":"km"}},
  {"id":"run-distance-cutoff","name":"Running","start":"2026-04-01T00:00:55Z","duration":450,"distance":{"qty":2,"units":"km"}},
  {"id":"run-short","name":"Running","start":"2026-04-01T00:00:52Z","duration":450,"distance":{"qty":1999.99,"units":"m"}},
  {"id":"hike-fast","name":"Hiking","start":"2026-04-01T00:00:58Z","duration":905,"distance":{"qty":2.1,"units":"km"}},
  {"id":"hike-slow","name":"Hiking","start":"2026-04-01T00:00:57Z","duration":1200,"distance":{"qty":2.1,"units":"km"}},
  {"id":"hike-cutoff","name":"Hiking","start":"2026-04-01T00:00:59Z","duration":900,"distance":{"qty":2,"units":"km"}},
  {"id":"walk-slow","name":"Walking","start":"2026-04-01T00:00:49Z","duration":1499.5,"distance":{"qty":2000.01,"units":"m"}},
  {"id":"walk-cutoff","name":"Walking","start":"2026-04-01T00:00:51Z","duration":900,"distance":{"qty":2,"units":"km"}},
  {"id":"walk-short","name":"Walking","start":"2026-04-01T00:00:50Z","duration":300,"distance":{"qty":1,"units":"km"}},
  {"id":"yoga-short","name":"Yoga","start":"2026-04-01T00:00:46Z","duration":59},
  {"id":"yoga-cutoff","name":"Yoga","start":"2026-04-01T00:00:48Z","duration":60},
  {"id":"yoga-long","name":"Yoga","start":"2026-04-01T00:00:47Z","duration":61},
  {"id":"indoor-long","name":"Indoor Running","start":"2026-04-01T00:00:56Z","duration":61,"distance":{"qty":0.5,"units":"km"}}
]}`

func assertFeedIDs(t *testing.T, h http.Handler, token string, want ...string) []blogActivity {
	t.Helper()
	response := request(h, "GET", "/activities.json", token, "", nil)
	var feed blogFeed
	if response.Code != 200 || json.Unmarshal(response.Body.Bytes(), &feed) != nil {
		t.Fatalf("unexpected feed: %d %s", response.Code, response.Body)
	}
	got := make([]string, 0, len(feed.Activities))
	for index, item := range feed.Activities {
		got = append(got, item.ID)
		if index < len(want) && classifyRecordForFeed(want[index], item.Kind, item.DistanceKM, item.DurationMinutes, activityMeasurements{}) != feedIncluded {
			t.Errorf("exported measurements do not meet the filter: %+v", item)
		}
	}
	expected := make([]string, 0, len(want))
	for _, id := range want {
		expected = append(expected, blogActivityID([]byte("writer"), id))
	}
	if !slices.Equal(got, expected) {
		t.Fatalf("exported IDs %v, want %v for %v", got, expected, want)
	}
	return feed.Activities
}

func assertBoundaryFeedDurations(t *testing.T, activities []blogActivity) {
	t.Helper()
	durations := make(map[string]float64, len(activities))
	for _, item := range activities {
		durations[item.ID] = item.DurationMinutes
	}
	for id, seconds := range map[string]float64{
		"hike-fast": 905, "indoor-long": 61, "run-fast": 959, "walk-slow": 1499.5, "yoga-long": 61,
	} {
		if minutes := durations[blogActivityID([]byte("writer"), id)]; minutes != seconds/60 {
			t.Errorf("%s has duration %v minutes, want %v", id, minutes, seconds/60)
		}
	}
}

func TestFeedDistanceRoundingWithPreciseDuration(t *testing.T) {
	const runDistance = 2.00014
	tests := []struct {
		name              string
		distance, minutes float64
		measured          activityMeasurements
		wantDistance      float64
		wantMinutes       float64
	}{
		{"legacy row", 2.1, 13, activityMeasurements{}, 2.1, 13},
		{"rounded distance retained", 2.0001, 13, activityMeasurements{runDistance, 779.5}, 2.0001, 779.5 / 60},
		{"previous threshold correction retained", 2, 16, activityMeasurements{2.00001, 959}, 2.00001, 959.0 / 60},
		{"precise duration also passes the threshold", 2.0001, 16, activityMeasurements{runDistance, 960.0625}, runDistance, 960.0625 / 60},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			distance, minutes := feedMetrics("run", tc.distance, tc.minutes, tc.measured)
			if distance != tc.wantDistance || minutes != tc.wantMinutes {
				t.Fatalf("feed metrics = (%v, %v), want (%v, %v)", distance, minutes, tc.wantDistance, tc.wantMinutes)
			}
			if status := classifyForFeed("run", distance, minutes, activityMeasurements{}); status != feedIncluded {
				t.Fatalf("published metrics fail the threshold: %v", status)
			}
		})
	}
}

func TestFilesystemFeedFiltersAndLogs(t *testing.T) {
	config := testConfig(t)
	var logBytes bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBytes, nil))
	h, err := New(config, logger)
	if err != nil {
		t.Fatal(err)
	}
	if result := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(feedBoundaryWorkouts)); result.Code != 204 {
		t.Fatalf("ingest returned %d: %s", result.Code, result.Body)
	}
	want := []string{"hike-cutoff", "hike-fast", "hike-slow", "indoor-long", "run-distance-cutoff", "run-fast", "walk-cutoff", "walk-slow", "yoga-cutoff", "yoga-long"}
	assertBoundaryFeedDurations(t, assertFeedIDs(t, h, config.ReadToken, want...))
	logs := logBytes.String()
	for _, field := range []string{`"published":10`, `"distance_filtered":2`, `"pace_filtered":1`, `"duration_filtered":1`, `"msg":"workout upload processed"`} {
		if !strings.Contains(logs, field) {
			t.Errorf("missing summary field %s in %s", field, logs)
		}
	}
	if strings.Contains(logs, "run-fast") || strings.Contains(logs, config.IngestToken) || strings.Contains(logs, config.ReadToken) {
		t.Fatal("successful request logs exposed an activity or token")
	}
	recovered, err := New(config, logger)
	if err != nil {
		t.Fatal(err)
	}
	assertBoundaryFeedDurations(t, assertFeedIDs(t, recovered, config.ReadToken, want...))
}

func TestRevisedWorkoutCanEnterAndLeaveFeed(t *testing.T) {
	config := testConfig(t)
	h := testHandler(t, config)
	for _, change := range []struct {
		seconds string
		want    []string
	}{
		{seconds: "1020"},
		{seconds: "1019", want: []string{"revised"}},
		{seconds: "1021"},
	} {
		body := `{"workouts":[{"id":"revised","name":"Running","start":"2026-04-01T00:00:00Z","duration":` +
			change.seconds + `,"distance":{"qty":2.125,"units":"km"}}]}`
		if result := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(body)); result.Code != 204 {
			t.Fatalf("ingest returned %d: %s", result.Code, result.Body)
		}
		assertFeedIDs(t, h, config.ReadToken, change.want...)
	}
}

const cyclingWorkouts = `{"workouts":[
  {"id":"outdoor-ride","name":"Cycling","isIndoor":false,"start":"2026-04-02T00:00:03Z","duration":65,"distance":{"qty":400,"units":"m"},"route":[{"longitude":114.05,"latitude":22.50},{"longitude":114.06,"latitude":22.51}]},
  {"id":"short-ride","name":"Outdoor Cycling","start":"2026-04-02T00:00:02Z","duration":59,"distance":{"qty":300,"units":"m"}},
  {"id":"indoor-ride","name":"Cycling","isIndoor":true,"start":"2026-04-02T00:00:01Z","duration":900,"distance":{"qty":4,"units":"km"}},
  {"id":"outdoor-run","name":"Running","start":"2026-04-02T00:00:00Z","duration":1200,"distance":{"qty":3,"units":"km"}}
]}`

func TestOutdoorCyclingFeed(t *testing.T) {
	config := testConfig(t)
	h := testHandler(t, config)
	if result := request(h, "POST", "/ingest", config.IngestToken, "application/json", strings.NewReader(cyclingWorkouts)); result.Code != 204 {
		t.Fatalf("ingest returned %d: %s", result.Code, result.Body)
	}
	assertFeedIDs(t, h, config.ReadToken, "outdoor-ride", "outdoor-run")
	var feed blogFeed
	if err := json.Unmarshal(export(t, h), &feed); err != nil {
		t.Fatal(err)
	}
	ride := feed.Activities[0]
	if ride.Kind != "ride" || ride.DistanceKM != 0.4 || ride.DurationMinutes != 65.0/60 || len(ride.Route) != 2 {
		t.Fatalf("unexpected outdoor ride: %+v", ride)
	}
	parsed, err := parseWorkouts([]byte(cyclingWorkouts))
	if err != nil || len(parsed) != 3 || parsed[1].ID != "short-ride" {
		t.Fatalf("outdoor rides should be stored regardless of the feed cutoff, indoors should be skipped: %+v, %v", parsed, err)
	}
}
