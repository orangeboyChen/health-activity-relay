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
	Item   activity
	Key    string
	Source string
}

func (entry incoming) sourceOr(source string) string {
	if entry.Source != "" {
		return entry.Source
	}
	return source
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
	Notes string `xml:"Notes"`
	Laps  []struct {
		Start    string  `xml:"StartTime,attr"`
		Distance float64 `xml:"DistanceMeters"`
		Seconds  float64 `xml:"TotalTimeSeconds"`
		Tracks   []struct {
			Points []tcxTrackpoint `xml:"Trackpoint"`
		} `xml:"Track"`
	} `xml:"Lap"`
}

func (item tcxWorkout) zeppType() (code string, found bool) {
	for line := range strings.SplitSeq(item.Notes, "\n") {
		provider, code, tagged := strings.Cut(strings.TrimSpace(line), "; sport type=")
		if tagged && (provider == "Source: Zepp Life cloud" || provider == "Source: Zepp Life") {
			return strings.TrimSpace(code), true
		}
	}
	return "", false
}

func (item tcxWorkout) deviceName() string {
	for line := range strings.SplitSeq(item.Notes, "\n") {
		if name, found := strings.CutPrefix(strings.TrimSpace(line), "Device: "); found {
			name = strings.TrimSpace(name)
			if len(name) <= 160 && !strings.ContainsAny(name, "\t\r") {
				return name
			}
		}
	}
	return ""
}

func (item tcxWorkout) sportKind() string {
	sport := strings.ToLower(strings.TrimSpace(item.Sport))
	return map[string]string{"running": "run", "walking": "walk", "hiking": "hike", "biking": "ride"}[sport]
}

func (item tcxWorkout) classification() (kind, title, source string) {
	kind = item.sportKind()
	code, tagged := item.zeppType()
	if !tagged {
		return kind, item.Sport, "tcx"
	}
	zepp := map[string][2]string{
		"1":  {"run", "Outdoor running"},
		"6":  {"walk", "Outdoor walking"},
		"8":  {"treadmill", "Treadmill"},
		"9":  {"ride", "Outdoor cycling"},
		"13": {"hike", "Hiking"},
		"14": {"swim", "Pool swimming"},
		"16": {"workout", "Workout"},
		"17": {"workout", "Tennis"},
	}
	if known, ok := zepp[code]; ok {
		return known[0], known[1], "zepp"
	}
	if kind != "" {
		return kind, item.Sport, "zepp"
	}
	if len(code) == 0 || len(code) > 3 || strings.Trim(code, "0123456789") != "" {
		return "workout", "Zepp Life workout", "zepp"
	}
	return "workout", "Zepp Life workout (type " + code + ")", "zepp"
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
		kind, title, source := item.classification()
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
		validDistance := positiveFinite(metres) || (source == "zepp" && metres == 0 && !isFootTrackKind(kind))
		if kind == "" || start.IsZero() || !validDistance || !positiveFinite(seconds) {
			continue
		}
		keyKind := kind
		if code, _ := item.zeppType(); code == "13" {
			// Match the previous classifier so an existing import keeps its identity.
			keyKind = item.sportKind()
			if keyKind == "" {
				keyKind = "workout"
			}
		}
		id := source + "-" + start.Format("20060102T150405.999999999Z") + "-" + keyKind
		normalized := activity{
			ID: id, Kind: kind, Title: title, Source: source, Date: start,
			DistanceKM: metres / 1000, DurationMinutes: seconds / 60,
			City: workoutCity(nil, route), Route: route,
			measurements: activityMeasurements{distanceKM: metres / 1000, durationSeconds: seconds},
		}
		if source == "zepp" {
			normalized.DeviceName = item.deviceName()
		}
		result.Workouts = append(result.Workouts, incoming{Item: normalized, Key: id, Source: source})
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
	initialCount := len(*out)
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
	if len(*out) == initialCount {
		return errors.New("ZIP archive does not contain TCX files")
	}
	return nil
}
