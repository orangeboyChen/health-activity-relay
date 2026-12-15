package relay

import (
	"archive/zip"
	"bytes"
	"errors"
	"mime/multipart"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

const sampleTCX = `<TrainingCenterDatabase xmlns="http://www.garmin.com/xmlschemas/TrainingCenterDatabase/v2"><Activities>
<Activity Sport="Running"><Id>2026-03-03T23:01:00Z</Id>
<Lap StartTime="2026-03-03T23:01:00Z"><TotalTimeSeconds>1801</TotalTimeSeconds><DistanceMeters>4990</DistanceMeters>
<Track><Trackpoint><Position><LatitudeDegrees>22.551</LatitudeDegrees><LongitudeDegrees>114.061</LongitudeDegrees></Position></Trackpoint>
<Trackpoint><Position><LatitudeDegrees>22.553</LatitudeDegrees><LongitudeDegrees>114.063</LongitudeDegrees></Position></Trackpoint></Track>
</Lap></Activity></Activities></TrainingCenterDatabase>`

func tcxZIP(t *testing.T, path string, body []byte) []byte {
	t.Helper()
	var data bytes.Buffer
	w := zip.NewWriter(&data)
	for name, content := range map[string][]byte{path: body, "notes.txt": []byte("ignore me"), "__MACOSX/._old.tcx": []byte("ignore me")} {
		file, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return data.Bytes()
}

func uploadForm(t *testing.T, url, name string, file []byte, merges string) (string, *bytes.Buffer) {
	t.Helper()
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	part, err := w.CreateFormFile("files", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = part.Write(file); err != nil {
		t.Fatal(err)
	}
	if merges != "" {
		if err = w.WriteField("merges", merges); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	return w.FormDataContentType(), &body
}

func TestTCXParsing(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		valid      bool
		distance   float64
		kind       string
	}{
		{"ordinary", sampleTCX, true, 4.99, "run"},
		{"short", strings.Replace(sampleTCX, "4990", "1200", 1), true, 1.2, "run"},
		{"fallback start", strings.Replace(sampleTCX, "<Id>2026-03-03T23:01:00Z</Id>", "", 1), true, 4.99, "run"},
		{"cycling", strings.Replace(sampleTCX, "Running", "Biking", 1), true, 4.99, "ride"},
		{"bad xml", "not xml", false, 0, ""},
		{"unsupported", strings.Replace(sampleTCX, "Running", "Other", 1), false, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := parseTCX(original{Name: "sample.tcx", Data: []byte(tc.body)}, "")
			if !tc.valid {
				if err == nil {
					t.Fatal("invalid file accepted")
				}
				return
			}
			if err != nil || len(file.Workouts) != 1 {
				t.Fatalf("%+v, %v", file, err)
			}
			item := file.Workouts[0].Item
			if item.DistanceKM != tc.distance || len(item.Route) != 2 || item.Kind != tc.kind || item.City == nil {
				t.Fatalf("%+v", item)
			}
		})
	}
}

func zeppTCX(sport, code string, distance int) string {
	return strings.NewReplacer(
		`Sport="Running"`, `Sport="`+sport+`"`,
		"4990", strconv.Itoa(distance),
		"</Lap></Activity>", "</Lap><Notes>Source: Zepp Life cloud; sport type="+code+"</Notes></Activity>",
	).Replace(sampleTCX)
}

func TestZeppLifeClassification(t *testing.T) {
	for _, tc := range []struct {
		sport, code, kind, title string
		distance                 int
	}{
		{"Running", "1", "run", "Outdoor running", 4990},
		{"Other", "6", "walk", "Outdoor walking", 4990},
		{"Running", "8", "treadmill", "Treadmill", 4990},
		{"Biking", "9", "ride", "Outdoor cycling", 4990},
		{"Other", "13", "hike", "Hiking", 540},
		{"Other", "14", "swim", "Pool swimming", 500},
		{"Other", "16", "workout", "Workout", 0},
		{"Other", "17", "workout", "Tennis", 0},
		{"Other", "", "workout", "Zepp Life workout", 0},
		{"Hiking", "42", "hike", "Hiking", 5000},
	} {
		t.Run(tc.code, func(t *testing.T) {
			body := strings.Replace(zeppTCX(tc.sport, tc.code, tc.distance),
				"<Notes>", "<Notes>Sport description\nDevice: Example watch\n", 1)
			imported, err := parseTCX(original{Name: "zepp.tcx", Data: []byte(body)}, "")
			if err != nil || len(imported.Workouts) != 1 {
				t.Fatalf("Zepp import: %+v %v", imported.Workouts, err)
			}
			item := imported.Workouts[0]
			if item.Source != "zepp" || item.Item.Source != "zepp" || item.Item.DeviceName != "Example watch" ||
				item.Item.Kind != tc.kind || item.Item.Title != tc.title ||
				item.Item.DistanceKM != float64(tc.distance)/1000 || item.Item.DurationMinutes != 1801.0/60 ||
				len(item.Item.Route) != 2 {
				t.Fatalf("incorrect Zepp activity: %+v", item)
			}
			if tc.code == "13" && (!strings.HasSuffix(item.Key, "-workout") || item.Item.feedStatus() != feedIncluded) {
				t.Fatalf("short Zepp hike lost its original import key or was excluded: %+v", item)
			}
		})
	}
}

func TestImportArchiveRequiresTCX(t *testing.T) {
	remaining := int64(5000)
	files := []original{}
	err := collectTCX("official.zip", tcxZIP(t, "SPORT/Sport.csv", []byte("type,distance")), &remaining, &files)
	if err == nil || !strings.Contains(err.Error(), "does not contain TCX") {
		t.Fatalf("CSV archive returned %v", err)
	}
}
func TestImportMultipartAndLimits(t *testing.T) {
	z := tcxZIP(t, "sub/track.TCX", []byte(sampleTCX))
	tests := []struct {
		name, kind, merges string
		data               []byte
		limit              int64
		valid              bool
	}{
		{"direct", "track.tcx", "{}", []byte(sampleTCX), 5000, true},
		{"zip", "tracks.zip", "", z, 5000, true},
		{"invalid zip", "invalid.zip", "", []byte("bad"), 5000, false},
		{"unsupported", "data.json", "", []byte("bad"), 5000, false},
		{"invalid merges", "track.tcx", "[", []byte(sampleTCX), 5000, false},
		{"request too large", "track.tcx", "", []byte(sampleTCX), 128, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			content, body := uploadForm(t, "/import", tc.kind, tc.data, tc.merges)
			req := httptest.NewRequest("POST", "/import", body)
			req.Header.Set("Content-Type", content)
			files, _, err := readImport(httptest.NewRecorder(), req, tc.limit)
			if (err == nil) != tc.valid || (tc.valid && len(files) != 1) {
				t.Fatalf("files: %d, err: %v", len(files), err)
			}
		})
	}
	remaining := int64(10)
	var out []original
	if !errors.Is(collectTCX("tracks.zip", z, &remaining, &out), errImportLimit) {
		t.Fatal("expected the decompressed size limit to apply")
	}
	req := httptest.NewRequest("POST", "/import", nil)
	if _, _, err := readImport(httptest.NewRecorder(), req, 5000); err == nil {
		t.Fatal("expected multipart validation")
	}
}
