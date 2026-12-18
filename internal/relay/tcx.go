package relay

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"path"
	"strings"
	"time"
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
	Time       string `xml:"Time"`
	Distance   string `xml:"DistanceMeters"`
	Altitude   string `xml:"AltitudeMeters"`
	HeartRate  string `xml:"HeartRateBpm>Value"`
	RunCadence string `xml:"Extensions>TPX>RunCadence"`
	Position   struct {
		Latitude  *float64 `xml:"LatitudeDegrees"`
		Longitude *float64 `xml:"LongitudeDegrees"`
	} `xml:"Position"`
}

type tcxWorkout struct {
	ID      string `xml:"Id"`
	Sport   string `xml:"Sport,attr"`
	Notes   string `xml:"Notes"`
	Creator struct {
		Name string `xml:"Name"`
	} `xml:"Creator"`
	Laps []tcxLap `xml:"Lap"`
}

type tcxLap struct {
	Start            string     `xml:"StartTime,attr"`
	Distance         float64    `xml:"DistanceMeters"`
	Seconds          float64    `xml:"TotalTimeSeconds"`
	AverageHeartRate string     `xml:"AverageHeartRateBpm>Value"`
	MaximumHeartRate string     `xml:"MaximumHeartRateBpm>Value"`
	Tracks           []tcxTrack `xml:"Track"`
}

type tcxTrack struct {
	Points []tcxTrackpoint `xml:"Trackpoint"`
}

func (item tcxWorkout) provider() (source, code string) {
	for line := range strings.SplitSeq(item.Notes, "\n") {
		provider, code, _ := strings.Cut(strings.TrimSpace(line), "; sport type=")
		switch provider {
		case "Source: Zepp Life cloud", "Source: Zepp Life":
			return "zepp", strings.TrimSpace(code)
		case "Source: Mi Fitness cloud", "Source: Mi Fitness":
			return "xiaomi", strings.TrimSpace(code)
		}
	}
	return "", ""
}

func (item tcxWorkout) deviceName() string {
	for line := range strings.SplitSeq(item.Notes, "\n") {
		if name, found := strings.CutPrefix(strings.TrimSpace(line), "Device: "); found {
			if name := cleanDeviceName(name); name != "" {
				return name
			}
		}
	}
	return ""
}

func cleanDeviceName(name string) string {
	name = strings.TrimSpace(name)
	if len(name) > 160 || strings.ContainsAny(name, "\t\r\n") {
		return ""
	}
	switch strings.ToLower(name) {
	case "strava", "strava with barometer":
		return ""
	default:
		return name
	}
}

func (item tcxWorkout) sportKind() string {
	sport := strings.ToLower(strings.TrimSpace(item.Sport))
	return map[string]string{"running": "run", "walking": "walk", "hiking": "hike", "biking": "ride"}[sport]
}

func (item tcxWorkout) classification(source, code string) (kind, title string) {
	kind = item.sportKind()
	switch source {
	case "xiaomi":
		switch code {
		case "1", "5":
			return "run", "Outdoor running"
		case "2", "207":
			return "walk", "Outdoor walking"
		case "3":
			return "treadmill", "Treadmill"
		case "4", "15":
			return "hike", "Hiking"
		case "6", "206":
			return "ride", "Outdoor cycling"
		case "7", "324":
			return "workout", "Indoor cycling"
		case "9", "10":
			return "swim", "Swimming"
		case "11":
			return "elliptical", "Elliptical"
		case "12":
			return "yoga", "Yoga"
		case "301", "302":
			return "stair", "Stair climbing"
		case "303", "308":
			return "strength", "Strength training"
		case "333":
			return "indoor_walk", "Indoor walking"
		}
		if kind == "" {
			return "workout", "Xiaomi workout"
		}
		return kind, item.Sport
	case "zepp":
		return zeppClassification(kind, item.Sport, code)
	default:
		return kind, item.Sport
	}
}

func zeppClassification(kind, sport, code string) (string, string) {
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
		return known[0], known[1]
	}
	if kind != "" {
		return kind, sport
	}
	if len(code) == 0 || len(code) > 3 || strings.Trim(code, "0123456789") != "" {
		return "workout", "Zepp Life workout"
	}
	return "workout", "Zepp Life workout (type " + code + ")"
}

func parseTCX(file original, requestedSource string) (importFile, error) {
	return parseLinkedTCX(file, requestedSource, nil)
}

func tcxDocument(data []byte) ([]tcxWorkout, error) {
	var doc struct {
		XMLName    xml.Name     `xml:"TrainingCenterDatabase"`
		Activities []tcxWorkout `xml:"Activities>Activity"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		return nil, errors.New("invalid TCX file")
	}
	return doc.Activities, nil
}

func (item tcxWorkout) identity(requestedSource string) (id, source, kind, title string, start time.Time, err error) {
	source, code := item.provider()
	if requestedSource != "" && requestedSource != "tcx" {
		if source != "" && source != requestedSource {
			err = errors.New("the TCX activity belongs to a different import source")
			return
		}
		source = requestedSource
	}
	if source == "" {
		source = "tcx"
	}
	kind, title = item.classification(source, code)
	start = parseDate(strings.TrimSpace(item.ID))
	for _, lap := range item.Laps {
		if !start.IsZero() {
			break
		}
		start = parseDate(lap.Start)
	}
	keyKind := kind
	if source == "xiaomi" {
		// Enriching an older export with a sport code can change its kind.
		keyKind = "workout"
	}
	if source == "zepp" && code == "13" {
		// Match the previous classifier so older imports keep their identity.
		keyKind = item.sportKind()
		if keyKind == "" {
			keyKind = "workout"
		}
	}
	id = source + "-" + start.Format("20060102T150405.999999999Z") + "-" + keyKind
	return
}

func parseLinkedTCX(file original, requestedSource string, linkedKinds map[string]string) (importFile, error) {
	workouts, err := tcxDocument(file.Data)
	if err != nil {
		return importFile{}, err
	}
	file.Type = "tcx"
	result := importFile{original: file}
	for _, item := range workouts {
		id, source, kind, title, start, err := item.identity(requestedSource)
		if err != nil {
			return importFile{}, err
		}
		var metres, seconds float64
		var route = []point{}
		for _, lap := range item.Laps {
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
		validDistance := positiveFinite(metres) || ((source == "zepp" || source == "xiaomi") && metres == 0 && !isFootTrackKind(kind))
		if kind == "" || start.IsZero() || !validDistance || !positiveFinite(seconds) {
			continue
		}
		normalized := activity{
			ID: id, Kind: kind, Title: title, Source: source, Date: start,
			DistanceKM: metres / 1000, DurationMinutes: seconds / 60,
			City: workoutCity(nil, route), Route: route,
			measurements: activityMeasurements{distanceKM: metres / 1000, durationSeconds: seconds},
		}
		if kind == "run" || linkedKinds[id] == "run" {
			normalized.BestEfforts = tcxBestEfforts(item.Laps, start, metres, seconds)
		}
		if isTrackKind(kind) || source == "tcx" || linkedKinds[id] == "hike" {
			// Admins can correct an imported track to hiking after import.
			normalized.AscentMeters = tcxAscent(item.Laps)
			normalized.AscentEstimated = normalized.AscentMeters != nil
		}
		if source == "zepp" || source == "xiaomi" {
			normalized.DeviceName = item.deviceName()
		}
		if source == "xiaomi" && normalized.DeviceName == "" {
			normalized.DeviceName = cleanDeviceName(item.Creator.Name)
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
