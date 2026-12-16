package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type activityFeed struct {
	UpdatedAt  *time.Time `json:"updatedAt"`
	Activities []activity `json:"activities"`
}

type store struct {
	directory string
	mu        sync.Mutex
	records   map[string]activity
	started   map[time.Time]string
	seen      map[[sha256.Size]byte]struct{}
	sequence  uint64
	snapshot  atomic.Pointer[feedSnapshot]
	pending   *pendingUpload

	syncArchive func(string) error
}

type pendingUpload struct {
	digest   [sha256.Size]byte
	updates  map[string]activity
	snapshot *feedSnapshot
}

func openStore(dataDir string) (*store, error) {
	directory := filepath.Join(dataDir, "uploads")
	if err := makeDirectory(directory); err != nil {
		return nil, err
	}
	// A prior process may have exited between renaming an upload and
	// syncing its directory. Make the recovered journal durable first.
	if err := syncDirectory(directory); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	store := &store{
		directory:   directory,
		records:     make(map[string]activity),
		started:     make(map[time.Time]string),
		seen:        make(map[[sha256.Size]byte]struct{}),
		syncArchive: syncDirectory,
	}
	var updatedAt *time.Time
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		timestamp, err := store.replay(entry.Name())
		if err != nil {
			return nil, fmt.Errorf("replay %s: %w", entry.Name(), err)
		}
		if timestamp != nil {
			updatedAt = timestamp
		}
	}
	snapshot, err := makeSnapshot(store.records, updatedAt)
	if err != nil {
		return nil, err
	}
	store.snapshot.Store(&snapshot)
	return store, nil
}

func (s *store) replay(name string) (*time.Time, error) {
	parts := strings.Split(strings.TrimSuffix(name, ".json"), "-")
	if len(parts) != 3 {
		return nil, errors.New("invalid upload filename")
	}
	sequence, seqErr := strconv.ParseUint(parts[0], 10, 64)
	millis, timeErr := strconv.ParseInt(parts[1], 10, 64)
	if seqErr != nil || timeErr != nil || sequence <= s.sequence {
		return nil, errors.New("invalid upload sequence or timestamp")
	}
	body, err := os.ReadFile(filepath.Join(s.directory, name))
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(body)
	if hex.EncodeToString(digest[:]) != parts[2] {
		return nil, errors.New("upload checksum mismatch")
	}
	items, err := parseWorkouts(body)
	if err != nil {
		return nil, err
	}
	updates, feedChanged := changedActivities(s.records, s.uniqueStarts(items))
	s.applyUpdates(updates)
	s.seen[digest] = struct{}{}
	s.sequence = sequence
	if !feedChanged {
		return nil, nil
	}
	timestamp := time.UnixMilli(millis).UTC()
	return &timestamp, nil
}

func (s *store) save(body []byte, items []activity) error {
	digest := sha256.Sum256(body)
	s.mu.Lock()
	defer s.mu.Unlock()

	// A rename can succeed even when syncing its directory fails. Finish
	// that upload before assigning another journal sequence.
	if err := s.commitPending(); err != nil {
		return err
	}
	if _, exists := s.seen[digest]; exists {
		return nil
	}

	timestamp := time.Now().UTC().Truncate(time.Millisecond)
	updates, feedChanged := changedActivities(s.records, s.uniqueStarts(items))
	var snapshot *feedSnapshot
	if feedChanged {
		next := maps.Clone(s.records)
		maps.Copy(next, updates)
		rebuilt, err := makeSnapshot(next, &timestamp)
		if err != nil {
			return err
		}
		snapshot = &rebuilt
	} else {
		current := *s.snapshot.Load()
		for id, item := range updates {
			if previous, exists := s.records[id]; exists {
				current.counts[previous.feedStatus()]--
			}
			current.counts[item.feedStatus()]++
		}
		if current.counts != s.snapshot.Load().counts {
			snapshot = &current
		}
	}
	sequence := s.sequence + 1
	name := fmt.Sprintf("%020d-%013d-%x.json", sequence, timestamp.UnixMilli(), digest)
	if err := archiveUpload(s.directory, name, body); err != nil {
		return err
	}

	s.pending = &pendingUpload{digest: digest, updates: updates, snapshot: snapshot}
	return s.commitPending()
}

// commitPending publishes an upload only after its archive entry is durable.
// It leaves the old snapshot available if the directory sync fails.
func (s *store) commitPending() error {
	if s.pending == nil {
		return nil
	}
	if err := s.syncArchive(s.directory); err != nil {
		return err
	}
	s.sequence++
	s.seen[s.pending.digest] = struct{}{}
	s.applyUpdates(s.pending.updates)
	if snapshot := s.pending.snapshot; snapshot != nil {
		s.snapshot.Store(snapshot)
	}
	s.pending = nil
	return nil
}

func activityStartKey(started time.Time) time.Time {
	return started.UTC().Truncate(time.Microsecond)
}

func (s *store) uniqueStarts(items []activity) []activity {
	claims := make(map[time.Time]string)
	moved := make(map[string]time.Time)
	var kept []activity
	for _, item := range items {
		start := activityStartKey(item.Date)
		owner, local := claims[start]
		if !local {
			owner = s.started[start]
		}
		if owner != "" && owner != item.ID {
			continue
		}
		previous, seen := moved[item.ID]
		if !seen {
			previous = activityStartKey(s.records[item.ID].Date)
		}
		if !previous.IsZero() && previous != start {
			claims[previous] = ""
		}
		claims[start], moved[item.ID] = item.ID, start
		kept = append(kept, item)
	}
	return kept
}

func (s *store) applyUpdates(updates map[string]activity) {
	for id := range updates {
		if previous, exists := s.records[id]; exists {
			delete(s.started, activityStartKey(previous.Date))
		}
	}
	for id, item := range updates {
		s.started[activityStartKey(item.Date)] = id
		s.records[id] = item
	}
}

// changedActivities compares only IDs touched by the upload. Resolve repeated
// IDs in upload order before comparing the final records with the current feed.
func changedActivities(current map[string]activity, items []activity) (map[string]activity, bool) {
	updates := make(map[string]activity)
	for _, item := range items {
		previous, exists := updates[item.ID]
		if !exists {
			previous = current[item.ID]
		}
		if isTrackKind(item.Kind) && len(previous.Route) > len(item.Route) {
			item.Route = previous.Route
			if item.City == nil {
				item.City = previous.City
			}
		}
		if item.AscentMeters == nil && previous.AscentMeters != nil && previous.Date.Equal(item.Date) &&
			previous.measurements == item.measurements {
			item.AscentMeters, item.AscentEstimated = previous.AscentMeters, previous.AscentEstimated
		}
		if item.Kind == "run" && previous.Kind == "run" && len(previous.BestEfforts) > 0 &&
			previous.Date.Equal(item.Date) && previous.measurements == item.measurements {
			// A partial re-export can update some distances without discarding
			// other efforts backed by the same workout measurements.
			merged := maps.Clone(previous.BestEfforts)
			maps.Copy(merged, item.BestEfforts)
			item.BestEfforts = merged
		}
		updates[item.ID] = item
	}
	feedChanged := false
	for id, item := range updates {
		previous, exists := current[id]
		wasPublished := exists && previous.feedStatus() == feedIncluded
		isPublished := item.feedStatus() == feedIncluded
		sameMeasurements := previous.measurements == item.measurements
		previousDistance, previousMinutes := previous.DistanceKM, previous.DurationMinutes
		if wasPublished && isPublished && !sameMeasurements {
			previousDistance, previousMinutes = feedMetrics(previous.Kind, previous.DistanceKM, previous.DurationMinutes, previous.measurements)
		}
		previous.measurements = item.measurements
		recordChanged := !exists || !reflect.DeepEqual(previous, item)
		metricsChanged := false
		if !recordChanged && !sameMeasurements && wasPublished && isPublished {
			distance, minutes := feedMetrics(item.Kind, item.DistanceKM, item.DurationMinutes, item.measurements)
			metricsChanged = distance != previousDistance || minutes != previousMinutes
		}
		feedChanged = feedChanged || wasPublished != isPublished || (isPublished && (recordChanged || metricsChanged))
		if !recordChanged && sameMeasurements {
			delete(updates, id)
		}
	}
	return updates, feedChanged
}

func makeSnapshot(records map[string]activity, updatedAt *time.Time) (feedSnapshot, error) {
	snapshot := feedSnapshot{}
	items := []activity{}
	for _, item := range records {
		if snapshot.counts.include(item.feedStatus()) {
			item.DistanceKM, item.DurationMinutes = feedMetrics(item.Kind, item.DistanceKM, item.DurationMinutes, item.measurements)
			items = append(items, item)
		}
	}
	slices.SortFunc(items, func(a, b activity) int {
		if order := b.Date.Compare(a.Date); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	body, err := json.Marshal(activityFeed{UpdatedAt: updatedAt, Activities: items})
	snapshot.body = body
	return snapshot, err
}

func archiveUpload(directory, name string, body []byte) error {
	file, err := os.CreateTemp(directory, ".upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()

	if _, err := file.Write(body); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(directory, name))
}

// makeDirectory persists each newly created directory entry in its parent.
func makeDirectory(path string) error {
	parent := filepath.Dir(path)
	err := os.Mkdir(path, 0o700)
	if errors.Is(err, os.ErrNotExist) && parent != path {
		if err := makeDirectory(parent); err != nil {
			return err
		}
		err = os.Mkdir(path, 0o700)
	}
	if errors.Is(err, os.ErrExist) {
		if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
			return syncDirectory(parent)
		}
	}
	if err != nil {
		return err
	}
	if err := syncDirectory(parent); err != nil {
		// This directory is still empty and can be created again on retry.
		_ = os.Remove(path)
		return err
	}
	return nil
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}

var errInvalidWorkout = errors.New("invalid Workout JSON")

func (s *store) ingestBody(_ context.Context, body []byte) error {
	items, err := parseWorkouts(body)
	if err != nil {
		return errInvalidWorkout
	}
	return s.save(body, items)
}

func (s *store) loadFeed(_ context.Context) (feedSnapshot, error) {
	return *s.snapshot.Load(), nil
}
