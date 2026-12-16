package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type activityRace struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

func (race activityRace) validated() (activityRace, error) {
	race.Name = strings.TrimSpace(race.Name)
	race.URL = strings.TrimSpace(race.URL)
	if race.Name == "" && race.URL != "" {
		return activityRace{}, errors.New("enter a race name before adding a link")
	}
	if utf8.RuneCountInString(race.Name) > 160 || strings.IndexFunc(race.Name, unicode.IsControl) != -1 {
		return activityRace{}, errors.New("enter a race name of up to 160 characters on one line")
	}
	if race.URL != "" {
		link, err := url.Parse(race.URL)
		if len(race.URL) > 2048 || err != nil || link.Hostname() == "" ||
			link.User != nil || (link.Scheme != "https" && link.Scheme != "http") {
			return activityRace{}, errors.New("enter a full HTTP or HTTPS race link without credentials")
		}
	}
	return race, nil
}

func (a *adminService) updateRace(w http.ResponseWriter, r *http.Request) {
	var change struct {
		Name *string `json:"name"`
		URL  string  `json:"url"`
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	if err != nil || json.Unmarshal(body, &change) != nil || change.Name == nil {
		http.Error(w, "supply a race name, or an empty name to remove the race", http.StatusBadRequest)
		return
	}
	race, err := (activityRace{Name: *change.Name, URL: change.URL}).validated()
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	started := time.Now()
	if err := a.store.setActivityRace(r.Context(), r.PathValue("id"), race); err != nil {
		a.failed(w, err)
		return
	}
	a.logger.InfoContext(r.Context(), "activity race saved", "elapsed", time.Since(started))
	w.WriteHeader(http.StatusNoContent)
}

func (s postgresStore) setActivityRace(ctx context.Context, id string, race activityRace) error {
	return s.write(ctx, func(tx *gorm.DB) (bool, error) {
		var row relayActivityRow
		err := tx.Select("id", "kind", "distance", "minutes", "run_distance", "run_seconds", "hidden", "deleted", "race_name", "race_url").
			Take(&row, clause.Eq{Column: "id", Value: id}).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, errNotFound
		}
		if err != nil {
			return false, err
		}
		if row.Deleted {
			return false, errDeletedActivity
		}
		if row.RaceName == race.Name && row.RaceURL == race.URL {
			return false, nil
		}
		err = tx.Model(&row).Updates(map[string]any{"race_name": race.Name, "race_url": race.URL}).Error
		return row.feedStatus() == feedIncluded, err
	})
}
