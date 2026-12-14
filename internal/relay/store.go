package relay

import (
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
	seen      map[[sha256.Size]byte]struct{}
	sequence  uint64
	snapshot  atomic.Pointer[[]byte]
}

func openStore(dataDir string) (*store, error) {
	directory := filepath.Join(dataDir, "uploads")
	if err := os.MkdirAll(directory, 0o700); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}
	store := &store{
		directory: directory,
		records:   make(map[string]activity),
		seen:      make(map[[sha256.Size]byte]struct{}),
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
	next, changed := merge(s.records, items)
	s.records = next
	s.seen[digest] = struct{}{}
	s.sequence = sequence
	if !changed {
		return nil, nil
	}
	timestamp := time.UnixMilli(millis).UTC()
	return &timestamp, nil
}

func (s *store) save(body []byte, items []activity) error {
	digest := sha256.Sum256(body)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.seen[digest]; exists {
		return nil
	}

	timestamp := time.Now().UTC().Truncate(time.Millisecond)
	next, changed := merge(s.records, items)
	var snapshot []byte
	if changed {
		var err error
		snapshot, err = makeSnapshot(next, &timestamp)
		if err != nil {
			return err
		}
	}
	sequence := s.sequence + 1
	name := fmt.Sprintf("%020d-%013d-%x.json", sequence, timestamp.UnixMilli(), digest)
	if err := archiveUpload(s.directory, name, body); err != nil {
		return err
	}

	s.sequence = sequence
	s.seen[digest] = struct{}{}
	s.records = next
	if changed {
		s.snapshot.Store(&snapshot)
	}
	return nil
}

func merge(current map[string]activity, items []activity) (map[string]activity, bool) {
	next := maps.Clone(current)
	for _, item := range items {
		previous := next[item.ID]
		if len(previous.Route) > len(item.Route) {
			item.Route = previous.Route
		}
		next[item.ID] = item
	}
	equal := maps.EqualFunc(current, next, func(a, b activity) bool { return reflect.DeepEqual(a, b) })
	return next, !equal
}

func makeSnapshot(records map[string]activity, updatedAt *time.Time) ([]byte, error) {
	items := slices.Collect(maps.Values(records))
	if items == nil {
		items = []activity{}
	}
	slices.SortFunc(items, func(a, b activity) int {
		if order := b.Date.Compare(a.Date); order != 0 {
			return order
		}
		return strings.Compare(a.ID, b.ID)
	})
	return json.Marshal(activityFeed{UpdatedAt: updatedAt, Activities: items})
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
