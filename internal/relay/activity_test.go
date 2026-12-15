package relay

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNormalizeActivity(t *testing.T) {
	raw := `{"workouts":[
	  8, {"id":"unknown","name":"Other","start":"2026-04-01T00:00:00Z","duration":60},
	  {"id":"bad-date","name":"Yoga","start":"tomorrow","duration":60},
	  {"id":"short-run","name":"Running","start":"2026-04-01T00:00:00Z","duration":120,"distance":{"qty":0.1,"units":"km"}},
	  {"id":"run","name":"跑步","start":"2026-04-01 08:00:00 +08:00","duration":1260,
	   "distance":{"qty":3.2,"units":"mi"},"temperature":{"qty":68,"units":"degF"},
	   "humidity":{"qty":63.2,"units":"%"},"elevationUp":{"qty":100,"units":"ft"},
	   "airQualityIndex":601,"airQuality":{"qty":"47"},"place":" Synthetic Park ","placeEn":" Example Park ",
	   "city":{"name":" Example City ","nameEn":" Test City ","longitude":3,"latitude":4},
	   "route":[{"longitude":200,"latitude":1},{"latitude":3},{"longitude":11,"latitude":21}]},
	  {"id":"indoor","name":"Running","isIndoor":true,"start":"2026-04-01T02:01:00Z","duration":70,
	   "distance":{"qty":1000,"units":"m"},"route":[{"longitude":1,"latitude":2}]},
	  {"id":"walk","name":"Walking","isIndoor":true,"start":"2026-04-01 00:00:00","duration":360,
	   "metadata":{"HKAirQualityIndex":"90"},"temperature":{"qty":7,"units":"degC"}},
	  {"id":"outdoor","name":"Outdoor Walk","start":"2026-04-01T00:00:00","duration":360,
	   "distance":{"qty":2,"units":"km"},"route":[{"longitude":4,"latitude":5}],"city":" Sample City "},
	  {"id":"yoga","name":"Yoga","start":"2026-04-01T00:00:00Z","duration":360,
	   "distance":{"qty":15,"units":"km"},"temperature":{"qty":10,"units":"other"},"aqi":49}
	]}`
	activities, err := parseWorkouts([]byte(raw))
	if err != nil || len(activities) != 6 {
		t.Fatalf("wrong normalized activity count: %d %v", len(activities), err)
	}
	run := activities[1]
	if run.Kind != "run" || run.DistanceKM != 5.1499 || *run.Temperature != 20 || *run.Humidity != 63 ||
		*run.AscentMeters != 30 || *run.AirQualityIndex != 47 || run.Place != "Synthetic Park" ||
		run.PlaceEn != "Example Park" || run.City.NameEn != "Test City" || run.City.Name != "Example City" || len(run.Route) != 1 || run.Route[0] != (point{11, 21}) {
		t.Fatalf("wrong running metadata: %+v", run)
	}
	treadmill, walk, outdoor, yoga := activities[2], activities[3], activities[4], activities[5]
	if treadmill.Kind != "treadmill" || treadmill.DistanceKM != 1 || len(treadmill.Route) != 0 ||
		walk.Kind != "indoor_walk" || *walk.AirQualityIndex != 90 || *walk.Temperature != 7 ||
		outdoor.City.Name != "Sample City" || outdoor.City.Longitude != 4 ||
		yoga.DistanceKM != 0 || yoga.Temperature != nil || *yoga.AirQualityIndex != 49 {
		t.Fatalf("wrong activity kind or metadata: %+v", activities)
	}
}

func TestRunningEfforts(t *testing.T) {
	record := `{"id":"effort","name":"Running","start":"2026-04-01T00:00:00Z","duration":4800,"distance":{"qty":12,"units":"km"},
	  "splits":[{"targetDistance":{"qty":1,"units":"km"},"items":[` +
		strings.Repeat(`{"metrics":{"distance":{"qty":1,"units":"km"}},"elapsedDuration":300},`, 11) +
		`{"metrics":{"distance":{"qty":1,"units":"km"}},"elapsedDuration":120}]}]}`
	var input workout
	if err := json.Unmarshal([]byte(record), &input); err != nil {
		t.Fatal(err)
	}
	result, ok := input.normalize()
	if !ok || result.BestEfforts["5k"] != 1320 || result.BestEfforts["10k"] != 2820 ||
		len(result.BestEfforts) != 2 {
		t.Fatalf("wrong best efforts: %v", result.BestEfforts)
	}
	input.Splits[0].Items[3].ElapsedTime = 0
	if result := bestEfforts(input.Splits); len(result) != 0 {
		t.Fatalf("produced best efforts from an invalid split: %v", result)
	}
}

func TestReplayRejectsCorruptUploads(t *testing.T) {
	for _, which := range []string{"bad name", "bad sequence", "wrong digest", "unreadable entry"} {
		t.Run(which, func(t *testing.T) {
			config := testConfig(t)
			store, err := openStore(config.DataDir)
			if err != nil {
				t.Fatal(err)
			}
			body := readFixture(t)
			items, err := parseWorkouts(body)
			if err != nil {
				t.Fatal(err)
			}
			if err := store.save(body, items); err != nil {
				t.Fatal(err)
			}
			entries, err := os.ReadDir(store.directory)
			if err != nil {
				t.Fatal(err)
			}
			entry := filepath.Join(store.directory, entries[0].Name())
			switch which {
			case "bad name":
				err = os.Rename(entry, filepath.Join(store.directory, "bad.json"))
			case "bad sequence":
				err = os.Rename(entry, filepath.Join(store.directory, "bad-1-00.json"))
			case "wrong digest":
				err = os.WriteFile(entry, []byte("changed"), 0o600)
			case "unreadable entry":
				err = os.Mkdir(filepath.Join(store.directory, "00000000000000000002-1-00.json"), 0o700)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err := openStore(config.DataDir); err == nil {
				t.Fatal("invalid upload archive was silently accepted")
			}
		})
	}
}

func TestFeedKeepsOneActivityPerStartAndOrdersByDate(t *testing.T) {
	handler := testHandler(t, testConfig(t))
	body := `{"workouts":[
	  {"id":"z","name":"Yoga","start":"2026-04-02T00:00:00Z","duration":360},
	  {"id":"older","name":"Yoga","start":"2026-04-01T00:00:00Z","duration":360},
	  {"id":"a","name":"Yoga","start":"2026-04-02T00:00:00Z","duration":360}
	]}`
	response := request(handler, "POST", "/ingest", "writer", "application/json", strings.NewReader(body))
	if response.Code != 204 {
		t.Fatalf("upload returned %d: %s", response.Code, response.Body)
	}
	var snapshot blogFeed
	if err := json.Unmarshal(export(t, handler), &snapshot); err != nil {
		t.Fatal(err)
	}
	activities := snapshot.Activities
	if len(activities) != 2 || activities[0].ID != blogActivityID([]byte("writer"), "z") || activities[1].ID != blogActivityID([]byte("writer"), "older") {
		t.Fatalf("unexpected activity order: %+v", activities)
	}
}

func TestClassifyWalkingWithIndoorFlag(t *testing.T) {
	activities, err := parseWorkouts([]byte(`{"data":{"workouts":[
	  {"id":"outdoor","name":"Walking","isIndoor":false,"start":"2026-04-01T00:00:00Z","duration":1800,
	   "distance":{"qty":2.5,"units":"km"},"route":[{"longitude":114.06,"latitude":22.55}]},
	  {"id":"indoor","name":"Walking","isIndoor":true,"start":"2026-04-01T00:00:00Z","duration":900,
	   "distance":{"qty":1,"units":"km"},"route":[{"longitude":114.06,"latitude":22.55}]}
	]}}`))
	if err != nil || len(activities) != 2 {
		t.Fatalf("expected outdoor and indoor walks, got %+v (%v)", activities, err)
	}
	if outdoor := activities[0]; outdoor.ID != "outdoor" || outdoor.Kind != "walk" || len(outdoor.Route) != 1 {
		t.Fatalf("expected an outdoor walk with GPS, got %+v", outdoor)
	}
	if indoor := activities[1]; indoor.ID != "indoor" || indoor.Kind != "indoor_walk" || len(indoor.Route) != 0 {
		t.Fatalf("expected an indoor walk without GPS, got %+v", indoor)
	}
}
