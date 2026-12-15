package relay

import (
	"archive/zip"
	"bytes"
	"errors"
	"mime/multipart"
	"net/http/httptest"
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
			file, err := parseTCX(original{Name: "sample.tcx", Data: []byte(tc.body)})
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
