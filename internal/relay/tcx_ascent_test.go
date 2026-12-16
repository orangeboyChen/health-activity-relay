package relay

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

func trackAltitudes(start time.Time, values ...string) []tcxTrackpoint {
	points := make([]tcxTrackpoint, len(values))
	for i, value := range values {
		points[i] = tcxTrackpoint{
			Time:     start.Add(time.Duration(10*i) * time.Second).Format(time.RFC3339),
			Altitude: value,
		}
	}
	return points
}

func syntheticHikeTCX(start time.Time, sport, notes string) original {
	points := trackAltitudes(start, "100", "103", "107", "107", "106", "103", "100", "100", "101", "104", "106", "106")
	file := timedTCX([]tcxLap{{Distance: 4000, Seconds: 3600, Tracks: []tcxTrack{{Points: points}}}}, start, notes)
	file.Data = []byte(strings.Replace(string(file.Data), `Sport="Running"`, `Sport="`+sport+`"`, 1))
	return file
}

func TestTCXAscentAccumulatesObservedClimbs(t *testing.T) {
	for _, entry := range []struct{ source, sport, notes string }{
		{"tcx", "Hiking", ""},
		{"zepp", "Walking", "Source: Zepp Life cloud; sport type=13"},
		{"xiaomi", "Other", "Source: Mi Fitness cloud; sport type=4"},
	} {
		t.Run(entry.source, func(t *testing.T) {
			parsed, err := parseTCX(syntheticHikeTCX(syntheticTCXStart, entry.sport, entry.notes), "")
			if err != nil || len(parsed.Workouts) != 1 {
				t.Fatalf("parse: %d, %v", len(parsed.Workouts), err)
			}
			item := parsed.Workouts[0].Item
			if item.Kind != "hike" || item.Source != entry.source || item.AscentMeters == nil ||
				*item.AscentMeters != 13 || !item.AscentEstimated || item.DistanceKM != 4 || item.DurationMinutes != 60 {
				t.Fatalf("unexpected hike: %+v", item)
			}
		})
	}
}

func TestTCXAscentGuardsAgainstNoiseAndGaps(t *testing.T) {
	for _, entry := range []struct {
		name   string
		values []string
		gap    bool
		want   string
	}{
		{"no altitude", []string{"", "", ""}, false, ""},
		{"only endpoints", []string{"100", "110"}, false, ""},
		{"zero-only recording", []string{"0", "0", "0", "0"}, false, ""},
		{"sea-level climb", []string{"0", "0", "2", "4", "4"}, false, "4"},
		{"flat noise", []string{"100", "101", "102", "101", "100", "99.5", "100"}, false, "0"},
		{"isolated spikes", []string{"88", "100", "100", "109", "100", "100", "95", "100", "100", "114"}, false, "0"},
		{"unusable readings", []string{"NaN", "100", "112", "9001", "113", "100", "-501"}, false, ""},
		{"large vertical jump splits two observed climbs", []string{"100", "108", "115", "190", "195", "200"}, false, "25"},
		{"long gap splits two observed climbs", []string{"100", "105", "110", "120", "125", "130"}, true, "20"},
		{"missing sample splits two observed climbs", []string{"100", "105", "110", "", "120", "125", "130"}, false, "20"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			points := trackAltitudes(syntheticTCXStart, entry.values...)
			if entry.gap {
				for index := 3; index < len(points); index++ {
					points[index].Time = parseDate(points[index].Time).Add(2 * time.Minute).Format(time.RFC3339)
				}
			}
			result := tcxAscent([]tcxLap{{Tracks: []tcxTrack{{Points: points}}}})
			got := ""
			if result != nil {
				got = strconv.FormatFloat(*result, 'f', 0, 64)
			}
			if got != entry.want {
				t.Fatalf("ascent: %q, want %q", got, entry.want)
			}
		})
	}
}

func TestTCXAscentCrossesLapBoundariesButNotSeparateTracks(t *testing.T) {
	first := trackAltitudes(syntheticTCXStart, "100", "105", "110")
	nextStart := syntheticTCXStart.Add(20 * time.Second)
	second := trackAltitudes(nextStart, "110", "115", "120")
	laps := []tcxLap{{Tracks: []tcxTrack{{Points: first}}}, {Tracks: []tcxTrack{{Points: second}}}}
	if result := tcxAscent(laps); result == nil || *result != 20 {
		t.Fatalf("continuous lap boundary returned %v", result)
	}
	third := trackAltitudes(nextStart.Add(20*time.Second), "140", "145", "150")
	laps[1].Tracks = append(laps[1].Tracks, tcxTrack{Points: third})
	if result := tcxAscent(laps); result == nil || *result != 30 {
		t.Fatalf("separate segments returned %v", result)
	}
}

func TestLegacyTCXHikesBackfillAscentFromTheSameOriginal(t *testing.T) {
	store, handler := openTCXEffortTestStore(t)
	for index, entry := range []struct{ source, sport, notes string }{
		{"tcx", "Walking", ""},
		{"zepp", "Walking", "Source: Zepp Life cloud; sport type=13"},
		{"xiaomi", "Other", "Source: Mi Fitness cloud; sport type=4"},
	} {
		t.Run(entry.source, func(t *testing.T) {
			ctx := t.Context()
			start := syntheticTCXStart.AddDate(0, 0, index)
			parsed, err := parseTCX(syntheticHikeTCX(start, entry.sport, entry.notes), "")
			if err != nil {
				t.Fatal(err)
			}
			item := parsed.Workouts[0].Item
			legacy := parsed
			legacy.Workouts = append([]incoming(nil), parsed.Workouts...)
			legacy.Workouts[0].Item.AscentMeters, legacy.Workouts[0].Item.AscentEstimated = nil, false
			if err := store.importFiles(ctx, "tcx", []importFile{legacy}, nil); err != nil {
				t.Fatal(err)
			}
			if entry.source == "tcx" {
				if err := store.setActivityKind(ctx, item.ID, "hike"); err != nil {
					t.Fatal(err)
				}
			}
			race := activityRace{Name: "Example hill walk"}
			if err := store.setActivityRace(ctx, item.ID, race); err != nil {
				t.Fatal(err)
			}
			if before := publicTCXTestActivity(t, handler, item.ID); before.AscentMeters != nil || before.Kind != "hike" {
				t.Fatalf("unexpected activity before reimport: %+v", before)
			}
			preview, err := store.preview(ctx, []importFile{parsed})
			if err != nil || len(preview) != 1 || !preview[0].Duplicate || !preview[0].MetadataUpdate {
				t.Fatalf("same-file preview did not offer backfill: %+v, %v", preview, err)
			}
			if err := store.importFiles(ctx, "tcx", []importFile{parsed}, nil); err != nil {
				t.Fatal(err)
			}
			after := publicTCXTestActivity(t, handler, item.ID)
			if after.AscentMeters == nil || *after.AscentMeters != 13 || after.Kind != "hike" ||
				after.Race == nil || *after.Race != race || after.Source != entry.source ||
				after.DistanceKM != 4 || after.DurationMinutes != 60 {
				t.Fatalf("unexpected activity after reimport: %+v", after)
			}
			if entry.source == "tcx" {
				if err := store.setActivityKind(ctx, item.ID, "walk"); err != nil {
					t.Fatal(err)
				}
				if walk := publicTCXTestActivity(t, handler, item.ID); walk.AscentMeters != nil {
					t.Fatalf("public walk unexpectedly includes ascent: %+v", walk)
				}
			}
		})
	}
}

func TestHealthHikeAscentTakesPrecedenceOverLinkedTCX(t *testing.T) {
	store, handler := openTCXEffortTestStore(t)
	for index, order := range []string{"Health first", "TCX first", "existing linked Health workout"} {
		t.Run(order, func(t *testing.T) {
			ctx := t.Context()
			start := syntheticTCXStart.AddDate(0, 0, index)
			parsed, err := parseTCX(syntheticHikeTCX(start, "Hiking", ""), "")
			if err != nil {
				t.Fatal(err)
			}
			activityID := parsed.Workouts[0].Item.ID
			healthID := "health-hike-" + start.Format("02")
			health := `{"workouts":[{"id":"` + healthID + `","name":"Hiking","start":"` + start.Format(time.RFC3339) +
				`","distance":{"qty":4,"units":"km"},"duration":3600,"elevationUp":{"qty":42,"units":"m"}}]}`
			importTCX := func() {
				t.Helper()
				if err := store.importFiles(ctx, "tcx", []importFile{parsed}, nil); err != nil {
					t.Fatal(err)
				}
			}
			importHealth := func(source string) {
				t.Helper()
				if err := store.ingestBody(ctx, []byte(source)); err != nil {
					t.Fatal(err)
				}
			}
			if order == "Health first" {
				activityID = healthID
			} else {
				importTCX()
			}
			if order == "existing linked Health workout" {
				importHealth(strings.Replace(health, `,"elevationUp":{"qty":42,"units":"m"}`, "", 1))
			}
			importHealth(health)
			importTCX()
			item := publicTCXTestActivity(t, handler, activityID)
			if item.AscentMeters == nil || *item.AscentMeters != 42 || item.Kind != "hike" {
				t.Fatalf("TCX estimate replaced measured Health data: %+v", item)
			}
			body, err := store.list(ctx, activityList{zone: time.UTC, limit: 25, page: 1})
			if err != nil {
				t.Fatal(err)
			}
			var page activityPage
			if err := json.Unmarshal(body, &page); err != nil {
				t.Fatal(err)
			}
			for _, activity := range page.Items {
				if _, exists := activity["ascentEstimated"]; exists {
					t.Fatal("admin response exposes internal ascent provenance")
				}
			}
		})
	}
}
