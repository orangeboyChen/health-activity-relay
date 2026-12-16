package relay

import (
	"context"
	"encoding/json"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var errActivityWithoutTCX = errors.New("only activities linked to a TCX import can change type")

var correctedTrackTitles = map[string]string{
	"run": "Outdoor running", "walk": "Outdoor walking", "hike": "Hiking",
}

// activityJSON projects administrator edits onto the imported data.
func activityJSON(row relayActivityRow) (map[string]json.RawMessage, error) {
	var item map[string]json.RawMessage
	if err := json.Unmarshal(row.Data, &item); err != nil {
		return nil, err
	}
	if item == nil {
		return nil, errors.New("invalid stored activity")
	}
	if title, corrected := correctedTrackTitles[row.KindOverride]; corrected {
		item["kind"], _ = json.Marshal(row.KindOverride)
		item["title"], _ = json.Marshal(title)
		if row.KindOverride != "run" {
			delete(item, "bestEfforts")
		}
	}
	delete(item, "ascentEstimated")
	if row.RaceName != "" {
		item["race"], _ = json.Marshal(activityRace{Name: row.RaceName, URL: row.RaceURL})
	}
	return item, nil
}

func (s postgresStore) setActivityKind(ctx context.Context, id, kind string) error {
	return s.write(ctx, func(tx *gorm.DB) (bool, error) {
		var row relayActivityRow
		err := tx.Select("id", "kind", "kind_override", "distance", "minutes", "run_distance", "run_seconds", "hidden", "deleted").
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

		err = tx.Select("activity_id").Where(&relaySourceRow{ActivityID: id, Source: "tcx"}).Take(&relaySourceRow{}).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, errActivityWithoutTCX
		}
		if err != nil || row.KindOverride == kind {
			return false, err
		}
		wasPublished := row.feedStatus() == feedIncluded
		row.Kind = kind
		err = tx.Model(&relayActivityRow{ID: id}).Updates(map[string]any{"kind": kind, "kind_override": kind}).Error
		return wasPublished || row.feedStatus() == feedIncluded, err
	})
}
