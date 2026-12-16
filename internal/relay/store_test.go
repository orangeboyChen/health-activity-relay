package relay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func saveBody(s *store, body []byte) error {
	items, err := parseWorkouts(body)
	if err != nil {
		return err
	}
	return s.save(body, items)
}

func TestDirectorySyncFailureKeepsSnapshotAndAllowsRetry(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "nested", "data")
	s, err := openStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	initial := s.snapshot.Load().body
	first := readFixture(t)
	second := []byte(`{"workouts":[{"id":"later","name":"Yoga","start":"2026-04-01T00:00:00Z","duration":1800}]}`)

	syncFailure := errors.New("directory temporarily unavailable")
	syncWorks := false
	s.syncArchive = func(path string) error {
		if !syncWorks {
			return syncFailure
		}
		return syncDirectory(path)
	}

	for _, body := range [][]byte{first, second} {
		if err := saveBody(s, body); !errors.Is(err, syncFailure) {
			t.Fatalf("expected a directory sync failure, got %v", err)
		}
		if actual := s.snapshot.Load().body; !bytes.Equal(actual, initial) || len(s.records) != 0 {
			t.Fatalf("applied an unacknowledged upload: %s", actual)
		}
		entries, err := os.ReadDir(s.directory)
		if err != nil || len(entries) != 1 || filepath.Ext(entries[0].Name()) != ".json" {
			t.Fatalf("expected only the first renamed upload, got %v (%v)", entries, err)
		}
	}

	syncWorks = true
	if err := saveBody(s, first); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(s.directory)
	if err != nil || len(entries) != 1 || bytes.Equal(s.snapshot.Load().body, initial) {
		t.Fatalf("the retry should publish the pending entry once: %v (%v)", entries, err)
	}
	if err := saveBody(s, second); err != nil {
		t.Fatal(err)
	}
	recovered, err := openStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if want, actual := s.snapshot.Load().body, recovered.snapshot.Load().body; !bytes.Equal(want, actual) {
		t.Fatalf("replay did not preserve the committed activity order: %s, want %s", actual, want)
	}
	var feed activityFeed
	if err := json.Unmarshal(recovered.snapshot.Load().body, &feed); err != nil || len(feed.Activities) != 2 {
		t.Fatalf("expected two durable activities after recovery: %+v (%v)", feed, err)
	}
}

func TestReclassifiedIndoorWorkoutDropsOutdoorRoute(t *testing.T) {
	s, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := saveBody(s, readFixture(t)); err != nil {
		t.Fatal(err)
	}
	indoor := []byte(`{"workouts":[{"id":"smoke-run-001","name":"Running","isIndoor":true,
	  "start":"2026-03-03T23:00:00Z","duration":1800,"distance":{"qty":5,"units":"km"}}]}`)
	if err := saveBody(s, indoor); err != nil {
		t.Fatal(err)
	}
	var feed activityFeed
	if err := json.Unmarshal(s.snapshot.Load().body, &feed); err != nil {
		t.Fatal(err)
	}
	if len(feed.Activities) != 1 || feed.Activities[0].Kind != "treadmill" ||
		len(feed.Activities[0].Route) != 0 || feed.Activities[0].City != nil {
		t.Fatalf("indoor workout retained outdoor location data: %+v", feed.Activities)
	}
}

func TestReplayKeepsSnapshotForBatchWithNoNetChanges(t *testing.T) {
	dataDir := t.TempDir()
	s, err := openStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	initial := []byte(`{"workouts":[{"id":"unchanged","name":"Yoga","start":"2026-04-01T00:00:00Z","duration":1800}]}`)
	if err := saveBody(s, initial); err != nil {
		t.Fatal(err)
	}
	before := s.snapshot.Load().body

	batch := []byte(`{"workouts":[
	  {"id":"unchanged","name":"Yoga","start":"2026-04-01T00:00:00Z","duration":3600},
	  {"id":"unchanged","name":"Yoga","start":"2026-04-01T00:00:00Z","duration":1800}
	]}`)
	if err := saveBody(s, batch); err != nil {
		t.Fatal(err)
	}
	if after := s.snapshot.Load().body; !bytes.Equal(before, after) {
		t.Fatalf("a batch with no net changes altered the snapshot: %s", after)
	}
	recovered, err := openStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if after := recovered.snapshot.Load().body; !bytes.Equal(before, after) {
		t.Fatalf("replaying a batch with no net changes altered the snapshot: %s", after)
	}
}

func TestSparseRunningExportPreservesBestEfforts(t *testing.T) {
	dataDir := t.TempDir()
	s, err := openStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	run := func(duration, splitSeconds int) []byte {
		record := fmt.Sprintf(`{"id":"running","name":"Running","start":"2026-04-01T00:00:00Z","duration":%d,"distance":{"qty":5,"units":"km"}`, duration)
		if splitSeconds != 0 {
			split := fmt.Sprintf(`{"metrics":{"distance":{"qty":1,"units":"km"}},"elapsedDuration":%d}`, splitSeconds)
			record += `,"splits":[{"targetDistance":{"qty":1,"units":"km"},"items":[` + strings.Repeat(split+",", 4) + split + `]}]`
		}
		return []byte(`{"workouts":[` + record + `}]}`)
	}
	assertEffort := func(want int) {
		t.Helper()
		var feed activityFeed
		if err := json.Unmarshal(s.snapshot.Load().body, &feed); err != nil {
			t.Fatal(err)
		}
		if len(feed.Activities) != 1 {
			t.Fatalf("expected one running workout, got %+v", feed)
		}
		if got := feed.Activities[0].BestEfforts["5k"]; got != want {
			t.Fatalf("5 km best effort = %d seconds, want %d", got, want)
		}
	}
	for _, upload := range []struct {
		duration, splitSeconds, expected int
	}{
		{1500, 300, 1500},
		{1500, 0, 1500},
		{1500, 294, 1470},
		{1501, 0, 0},
	} {
		if err := saveBody(s, run(upload.duration, upload.splitSeconds)); err != nil {
			t.Fatal(err)
		}
		assertEffort(upload.expected)
		s, err = openStore(dataDir)
		if err != nil {
			t.Fatal(err)
		}
		assertEffort(upload.expected)
	}

	// A correction within the same stored minute still changes the public
	// duration and must be replayed as a published update.
	before := s.snapshot.Load()
	if err := saveBody(s, run(1502, 0)); err != nil {
		t.Fatal(err)
	}
	after := s.snapshot.Load()
	var feed activityFeed
	if err := json.Unmarshal(after.body, &feed); err != nil {
		t.Fatal(err)
	}
	if before == after || len(feed.Activities) != 1 || feed.Activities[0].DurationMinutes != 1502.0/60 {
		t.Fatalf("precise measurement change did not update the feed: %s", after.body)
	}
	recovered, err := openStore(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after.body, recovered.snapshot.Load().body) || recovered.records["running"].measurements.durationSeconds != 1502 {
		t.Fatal("replay did not preserve the corrected duration")
	}
}
