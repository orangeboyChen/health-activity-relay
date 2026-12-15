package relay

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"strings"
)

type original struct {
	Name string
	Type string
	Data []byte
}

type incoming struct {
	Item activity
	Key  string
}

type importFile struct {
	original
	Workouts []incoming
}

type tcxTrackpoint struct {
	Position struct {
		Latitude  *float64 `xml:"LatitudeDegrees"`
		Longitude *float64 `xml:"LongitudeDegrees"`
	} `xml:"Position"`
}

type tcxWorkout struct {
	ID    string `xml:"Id"`
	Sport string `xml:"Sport,attr"`
	Laps  []struct {
		Start    string  `xml:"StartTime,attr"`
		Distance float64 `xml:"DistanceMeters"`
		Seconds  float64 `xml:"TotalTimeSeconds"`
		Tracks   []struct {
			Points []tcxTrackpoint `xml:"Trackpoint"`
		} `xml:"Track"`
	} `xml:"Lap"`
}

func parseTCX(file original) (importFile, error) {
	var doc struct {
		XMLName    xml.Name     `xml:"TrainingCenterDatabase"`
		Activities []tcxWorkout `xml:"Activities>Activity"`
	}
	if err := xml.Unmarshal(file.Data, &doc); err != nil {
		return importFile{}, errors.New("invalid TCX file")
	}
	file.Type = "tcx"
	result := importFile{original: file}
	for _, item := range doc.Activities {
		sport := strings.ToLower(strings.TrimSpace(item.Sport))
		kind := map[string]string{"running": "run", "walking": "walk", "hiking": "hike", "biking": "ride"}[sport]
		start := parseDate(strings.TrimSpace(item.ID))
		var metres, seconds float64
		var route = []point{}
		for _, lap := range item.Laps {
			if start.IsZero() {
				start = parseDate(lap.Start)
			}
			metres += lap.Distance
			seconds += lap.Seconds
			for _, track := range lap.Tracks {
				for _, tp := range track.Points {
					coords := coordinate{Longitude: tp.Position.Longitude, Latitude: tp.Position.Latitude}
					if p, ok := coords.point(); ok {
						route = append(route, p)
					}
				}
			}
		}
		if kind == "" || start.IsZero() || !positiveFinite(metres) || !positiveFinite(seconds) {
			continue
		}
		id := "tcx-" + start.Format("20060102T150405.999999999Z") + "-" + kind
		normalized := activity{
			ID: id, Kind: kind, Title: item.Sport, Date: start,
			DistanceKM: metres / 1000, DurationMinutes: seconds / 60,
			City: workoutCity(nil, route), Route: route,
			measurements: activityMeasurements{distanceKM: metres / 1000, durationSeconds: seconds},
		}
		result.Workouts = append(result.Workouts, incoming{Item: normalized, Key: id})
	}
	if len(result.Workouts) == 0 {
		return importFile{}, errors.New("no supported activities with a start time, distance and duration")
	}
	return result, nil
}

func positiveFinite(n float64) bool { return n > 0 && n <= 1e100 }

const maxImportFiles = 512

var errImportLimit = errors.New("upload exceeds the import size or file limit")

// collectTCX reads members in memory. ZIP paths are only used for display names.
func collectTCX(name string, data []byte, remaining *int64, out *[]original) error {
	if strings.EqualFold(path.Ext(name), ".tcx") {
		*remaining -= int64(len(data))
		if *remaining < 0 || len(*out) >= maxImportFiles {
			return errImportLimit
		}
		*out = append(*out, original{Name: path.Base(name), Type: "tcx", Data: data})
		return nil
	}
	if !strings.EqualFold(path.Ext(name), ".zip") {
		return errors.New("choose TCX or ZIP files")
	}
	z, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return errors.New("invalid ZIP archive")
	}
	for _, member := range z.File {
		if member.FileInfo().IsDir() || strings.HasPrefix(member.Name, "__MACOSX/") ||
			strings.HasPrefix(path.Base(member.Name), ".") || !strings.EqualFold(path.Ext(member.Name), ".tcx") {
			continue
		}
		if member.UncompressedSize64 > uint64(*remaining) || len(*out) >= maxImportFiles {
			return errImportLimit
		}
		rc, err := member.Open()
		if err != nil {
			return err
		}
		content, err := io.ReadAll(io.LimitReader(rc, *remaining+1))
		_ = rc.Close()
		if err != nil {
			return err
		}
		if err := collectTCX(member.Name, content, remaining, out); err != nil {
			return err
		}
	}
	return nil
}
