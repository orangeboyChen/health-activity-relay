package relay

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
)

func openTCXEffortTestStore(t *testing.T) (postgresStore, http.Handler) {
	t.Helper()
	_, c, h := managedForTest(t)
	db, closeDB, err := openPostgres(t.Context(), c.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeDB)
	archive, err := newS3Archive(c)
	if err != nil {
		t.Fatal(err)
	}
	return postgresStore{db: db, archive: archive}, h
}

func publicTCXTestActivity(t *testing.T, h http.Handler, id string) blogActivity {
	t.Helper()
	var feed blogFeed
	if err := json.Unmarshal(export(t, h), &feed); err != nil {
		t.Fatal(err)
	}
	key := blogActivityID([]byte("writer"), id)
	for _, item := range feed.Activities {
		if item.ID == key {
			return item
		}
	}
	t.Fatalf("no published activity for %q", id)
	return blogActivity{}
}

func TestManagedReimportBackfillsTCXEffortsFromIdenticalArchive(t *testing.T) {
	store, h := openTCXEffortTestStore(t)
	for i, test := range []struct{ source, notes string }{
		{"tcx", ""},
		{"zepp", "Source: Zepp Life cloud; sport type=1\nDevice: Example watch"},
		{"xiaomi", "Source: Mi Fitness cloud; sport type=1\nDevice: Example band"},
	} {
		t.Run(test.source, func(t *testing.T) {
			ctx := t.Context()
			start := syntheticTCXStart.AddDate(0, 0, i)
			points := gpsTrack(start, 100, 98, 30*time.Second)
			file := timedTCX([]tcxLap{{Distance: 10000, Seconds: 3000, Tracks: []tcxTrack{{Points: points}}}}, start, test.notes)
			parsed, err := parseTCX(file, "")
			if err != nil {
				t.Fatal(err)
			}
			legacy := parsed
			legacy.Workouts = append([]incoming(nil), parsed.Workouts...)
			legacy.Workouts[0].Item.BestEfforts = nil
			if err := store.importFiles(ctx, "tcx", []importFile{legacy}, nil); err != nil {
				t.Fatal(err)
			}
			id := parsed.Workouts[0].Item.ID
			if item := publicTCXTestActivity(t, h, id); len(item.BestEfforts) != 0 {
				t.Fatalf("legacy activity already has efforts: %+v", item)
			}
			race := activityRace{Name: "Example marathon", URL: "https://example.com/race"}
			if err := store.setActivityRace(ctx, id, race); err != nil {
				t.Fatal(err)
			}
			if test.source == "tcx" {
				if err := store.setActivityKind(ctx, id, "hike"); err != nil {
					t.Fatal(err)
				}
			}
			assertPreview := func(wantUpdate bool) {
				t.Helper()
				items, err := store.preview(ctx, []importFile{parsed})
				if err != nil || len(items) != 1 || !items[0].Duplicate || items[0].MetadataUpdate != wantUpdate {
					t.Fatalf("preview: %+v, %v", items, err)
				}
			}
			assertPreview(true)
			if err := store.importFiles(ctx, "tcx", []importFile{parsed}, nil); err != nil {
				t.Fatal(err)
			}
			assertPreview(false)
			if test.source == "tcx" {
				if item := publicTCXTestActivity(t, h, id); item.Kind != "hike" || len(item.BestEfforts) != 0 {
					t.Fatalf("reimport ignored manual type: %+v", item)
				}
				if err := store.setActivityKind(ctx, id, "run"); err != nil {
					t.Fatal(err)
				}
			}
			item := publicTCXTestActivity(t, h, id)
			if item.Source != test.source || !maps.Equal(item.BestEfforts, map[string]int{"5k": 1500, "10k": 3000}) ||
				item.Race == nil || *item.Race != race || item.DistanceKM != 10 || item.DurationMinutes != 50 {
				t.Fatalf("unexpected replayed activity: %+v", item)
			}
			var link relaySourceRow
			if err := store.db.WithContext(ctx).Where(&relaySourceRow{ActivityID: id}).Take(&link).Error; err != nil {
				t.Fatal(err)
			}
			if link.OriginalID != archiveName(file).ID {
				t.Fatalf("reimport changed the original link: %+v", link)
			}
			_, body, err := store.download(ctx, link.OriginalID)
			if err != nil {
				t.Fatal(err)
			}
			defer body.Close()
			if data, err := io.ReadAll(body); err != nil || !bytes.Equal(data, file.Data) {
				t.Fatalf("original archive changed: %v", err)
			}
		})
	}
}

func TestManagedLinkedTCXAugmentsButDoesNotReplaceHealthEfforts(t *testing.T) {
	store, h := openTCXEffortTestStore(t)
	for i, mode := range []string{"first link", "existing TCX link"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			start := syntheticTCXStart.AddDate(0, 0, i)
			id := "health-running-" + start.Format("02")
			oneKM := `{"metrics":{"distance":{"qty":1,"units":"km"}},"elapsedDuration":280}`
			workout := `{"workouts":[{"id":"` + id + `","name":"Running","start":"` + start.Format(time.RFC3339) +
				`","distance":{"qty":10,"units":"km"},"duration":3000,"place":"Example park","splits":[{"targetDistance":{"qty":1,"units":"km"},"items":[` +
				strings.Repeat(oneKM+",", 4) + oneKM + `]}]}]}`
			if err := store.ingestBody(ctx, []byte(workout)); err != nil {
				t.Fatal(err)
			}
			points := metricTrack(start, 200, 50, 15, 15)
			file := timedTCX([]tcxLap{{Distance: 10000, Seconds: 3000, Tracks: []tcxTrack{{Points: points}}}}, start, "")
			parsed, err := parseTCX(file, "")
			if err != nil {
				t.Fatal(err)
			}
			if mode == "existing TCX link" {
				legacy := parsed
				legacy.Workouts = append([]incoming(nil), parsed.Workouts...)
				legacy.Workouts[0].Item.BestEfforts = nil
				if err := store.importFiles(ctx, "tcx", []importFile{legacy}, nil); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.importFiles(ctx, "tcx", []importFile{parsed}, nil); err != nil {
				t.Fatal(err)
			}
			assertHealth := func(fiveK int) {
				t.Helper()
				item := publicTCXTestActivity(t, h, id)
				if item.Source != "health" || item.Place != "Example park" || !maps.Equal(item.BestEfforts, map[string]int{"5k": fiveK, "10k": 3000}) {
					t.Fatalf("linked TCX replaced the Health activity instead of filling its missing effort: %+v", item)
				}
			}
			assertHealth(1400)
			updated := strings.ReplaceAll(workout, `"elapsedDuration":280`, `"elapsedDuration":290`)
			if err := store.ingestBody(ctx, []byte(updated)); err != nil {
				t.Fatal(err)
			}
			assertHealth(1450)
		})
	}
}
