package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orangeboyChen/health-activity-relay/internal/trainingmcp"
)

const testMCPToken = "training-test-token"

const healthTrainingFixture = `{"data":{"workouts":[
	{"id":"other-workout","name":"Running","start":"2025-04-02 02:00:00 +0800","duration":600,"distance":{"qty":1,"units":"km"}},
	{"id":"private-short-run","name":"Running",
	 "start":"2025-04-03 00:01:00 +0800","end":"2025-04-03 00:08:00 +0800","duration":390,
	 "distance":{"qty":1.2,"units":"km"},"elevationUp":{"qty":15,"units":"m"},
	 "events":[{"type":"pause","start":"2025-04-03 00:02:00 +0800"},{"type":"segment","start":"2025-04-03 00:03:00 +0800"},{"type":"resume","start":"2025-04-03 00:03:00 +0800"}],
	 "stepCadence":{"qty":171,"units":"count/min"},
	 "stepCount":[{"date":"2025-04-03 00:01:04 +0800","qty":3,"units":"count"},
	              {"date":"2025-04-03 00:01:00 +0800","qty":2,"units":"count"},
	              {"date":"2025-04-03 00:01:02 +0800","qty":4,"units":"count"},
	              {"date":"invalid","qty":99,"units":"count"}],
	 "speed":{"qty":10.8,"units":"km/hr"},
	 "activeEnergyBurned":{"qty":120,"units":"kJ"},
	 "effortScore":{"qty":6,"units":"appleEffortScore"},
	 "heartRate":{"avg":{"qty":140,"units":"count/min"},"max":{"qty":162,"units":"count/min"}},
	 "heartRateData":[{"date":"2025-04-03 00:01:02 +0800","Avg":138,"Min":137,"Max":140},
	                  {"date":"2025-04-03 00:01:07 +0800","Avg":151,"Min":150,"Max":151}],
	 "route":[{"timestamp":"2025-04-03 00:01:00 +0800","latitude":1,"longitude":2,"altitude":-2,"verticalAccuracy":4,"speed":3.2},
	          {"timestamp":"2025-04-03 00:01:05 +0800","latitude":1.0001,"longitude":2,"altitude":1,"speed":-1}],
	 "segments":[{"start":"2025-04-03 00:01:05 +0800","end":"2025-04-03 00:02:05 +0800",
	              "elapsedDuration":60,"activeDuration":55,"metrics":{"distance":{"qty":200,"units":"m"},
	              "speed":{"qty":3.5,"units":"m/s"},"activeEnergy":{"qty":1,"units":"kcal"},
	              "heartRateMinimum":{"qty":130,"units":"bpm"},"paceKilometre":{"qty":275,"units":"s/km"}}}],
	 "splits":[{"targetDistance":{"qty":1,"units":"km"},"items":[{"elapsedDuration":320,"activeDuration":300,
	           "metrics":{"distance":{"qty":1,"units":"km"},"heartRateAverage":{"qty":145,"units":"count/min"}}}]}]}
]}}`

const tcxTrainingFixture = `<TrainingCenterDatabase><Activities>
<Activity Sport="Running"><Id>2025-04-04T10:00:00Z</Id>
<Lap StartTime="2025-04-04T10:00:00Z"><TotalTimeSeconds>100</TotalTimeSeconds><DistanceMeters>300</DistanceMeters>
<AverageHeartRateBpm><Value>139</Value></AverageHeartRateBpm><MaximumHeartRateBpm><Value>155</Value></MaximumHeartRateBpm>
<Track><Trackpoint><Time>2025-04-04T10:00:00Z</Time><DistanceMeters>0</DistanceMeters><AltitudeMeters>12</AltitudeMeters></Trackpoint>
<Trackpoint><Time>2025-04-04T10:00:04Z</Time><DistanceMeters>20</DistanceMeters><AltitudeMeters>14</AltitudeMeters>
<HeartRateBpm><Value>145</Value></HeartRateBpm></Trackpoint></Track></Lap>
<Lap StartTime="2025-04-04T10:02:00Z"><TotalTimeSeconds>100</TotalTimeSeconds><DistanceMeters>400</DistanceMeters>
<Track><Trackpoint><Time>2025-04-04T10:02:00Z</Time><DistanceMeters>0</DistanceMeters><AltitudeMeters>18</AltitudeMeters>
<HeartRateBpm><Value>invalid</Value></HeartRateBpm></Trackpoint></Track></Lap>
</Activity></Activities></TrainingCenterDatabase>`

type mockTrainingRepository struct {
	data trainingOriginal
	err  error
}

func (m mockTrainingRepository) SearchActivities(context.Context, trainingmcp.SearchInput) (trainingmcp.Page, error) {
	return trainingmcp.Page{Activities: []trainingmcp.Activity{{ID: "private-short-run"}}}, m.err
}

func (m mockTrainingRepository) GetActivity(context.Context, trainingmcp.ActivityInput) (trainingmcp.Activity, error) {
	return trainingmcp.Activity{
		ID: "private-short-run", ElapsedSeconds: m.data.ElapsedSeconds,
		AvgHeartRate: m.data.AvgHeartRate, MaxHeartRate: m.data.MaxHeartRate,
		Splits: m.data.Splits, Segments: m.data.Segments, Recorded: m.data.Recorded,
		PauseEvents: m.data.PauseEvents, ExportSource: m.data.Source,
	}, m.err
}

func (m mockTrainingRepository) GetActivitySeries(_ context.Context, input trainingmcp.SeriesInput) (trainingmcp.Series, error) {
	return m.data.series(input), m.err
}

type trainingTestTransport struct {
	base http.RoundTripper
}

func (t trainingTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	request := r.Clone(r.Context())
	request.Header.Set("Authorization", "Bearer "+testMCPToken)
	return t.base.RoundTrip(request)
}

func trainingClient(t *testing.T, handler http.Handler) *mcp.ClientSession {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	client := mcp.NewClient(&mcp.Implementation{Name: "training-test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: server.URL + "/mcp", HTTPClient: &http.Client{Transport: trainingTestTransport{http.DefaultTransport}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return session
}

func callTraining[T any](t *testing.T, session *mcp.ClientSession, name string, input any) T {
	t.Helper()
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: input})
	if err != nil {
		t.Fatal(err)
	}
	if result.IsError {
		t.Fatalf("tool %s failed: %#v", name, result.Content)
	}
	raw, err := json.Marshal(result.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestTrainingMCPToolsAndAuthorization(t *testing.T) {
	data, err := parseTrainingOriginal([]byte(healthTrainingFixture), "json", relaySourceRow{SourceID: "private-short-run"})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mountTrainingMCP(mux, "", mockTrainingRepository{}, slog.Default())
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/mcp", nil))
	if w.Code != http.StatusNotFound {
		t.Fatalf("disabled status = %d", w.Code)
	}
	mountTrainingMCP(mux, testMCPToken, mockTrainingRepository{data: data}, slog.Default())
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		for _, token := range []string{"", "old-public-feed-token", "ingest-token"} {
			r := httptest.NewRequest(method, "/mcp", nil)
			r.Header.Set("Authorization", "Bearer "+token)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != http.StatusUnauthorized || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("%s unauthorized response = %d %v", method, w.Code, w.Header())
			}
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer "+testMCPToken)
	r.Header.Set("Origin", "https://web.example")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("origin response = %d", w.Code)
	}
	session := trainingClient(t, mux)
	list, err := session.ListTools(t.Context(), nil)
	if err != nil || len(list.Tools) != 3 {
		t.Fatalf("tools: %#v (%v)", list, err)
	}
	for _, tool := range list.Tools {
		if tool.InputSchema == nil || tool.OutputSchema == nil || !tool.Annotations.ReadOnlyHint {
			t.Fatalf("invalid tool definition: %#v", tool)
		}
	}
	found := callTraining[trainingmcp.Page](t, session, "search_activities", trainingmcp.SearchInput{})
	if len(found.Activities) != 1 || found.Activities[0].ID != "private-short-run" {
		t.Fatalf("search: %+v", found)
	}
	detail := callTraining[trainingmcp.Activity](t, session, "get_activity", trainingmcp.ActivityInput{ActivityID: "private-short-run"})
	if detail.AvgHeartRate == nil || *detail.AvgHeartRate != 140 || detail.ElapsedSeconds == nil || *detail.ElapsedSeconds != 420 || len(detail.Splits) != 1 || len(detail.PauseEvents) != 2 || detail.PauseEvents[0].Elapsed != 60 {
		t.Fatalf("detail: %+v", detail)
	}
	series := callTraining[trainingmcp.Series](t, session, "get_activity_series", trainingmcp.SeriesInput{ActivityInput: trainingmcp.ActivityInput{ActivityID: "private-short-run"}})
	if len(series.Positions) != 2 || series.Positions[0].Latitude != nil || series.CoordinateSystem != "" || len(series.HeartRate) != 2 ||
		series.HeartRate[0].Elapsed != 2 || series.HeartRate[1].Elapsed != 7 || series.Positions[1].Elapsed != 5 || *series.Positions[0].Altitude != -2 {
		t.Fatalf("series: %+v", series)
	}
	series = callTraining[trainingmcp.Series](t, session, "get_activity_series", trainingmcp.SeriesInput{ActivityInput: trainingmcp.ActivityInput{ActivityID: "private-short-run"}, IncludeGPS: true, Axis: "distance_m"})
	if len(series.Positions) != 2 || series.Positions[0].Latitude == nil || series.CoordinateSystem != "wgs84" || len(series.HeartRate) != 1 || series.HeartRate[0].Distance == nil {
		t.Fatalf("distance-indexed series: %+v", series)
	}
	result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "search_activities", Arguments: trainingmcp.SearchInput{From: "invalid"}})
	if err != nil || !result.IsError {
		t.Fatalf("invalid search: %v (%v)", result, err)
	}
}

func TestTrainingMCPRecordedMetricsAndStepBuckets(t *testing.T) {
	data, err := parseHealthTraining([]byte(healthTrainingFixture), "private-short-run")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mountTrainingMCP(mux, testMCPToken, mockTrainingRepository{data: data}, slog.Default())
	session := trainingClient(t, mux)
	id := trainingmcp.ActivityInput{ActivityID: "private-short-run"}
	detail := callTraining[trainingmcp.Activity](t, session, "get_activity", id)
	rec := detail.Recorded
	if rec == nil || !equalMeasurement(rec.Cadence, 171) || !equalMeasurement(rec.TotalSteps, 9) ||
		!equalMeasurement(rec.Speed, 3) || !equalMeasurement(rec.Effort, 6) || !equalMeasurement(rec.Energy, 120) {
		t.Fatalf("recorded summary: %+v", rec)
	}
	if len(detail.Segments) != 1 {
		t.Fatalf("recorded segments: %+v", detail.Segments)
	}
	s := detail.Segments[0]
	if !equalMeasurement(s.StartSeconds, 5) || !equalMeasurement(s.EndSeconds, 65) ||
		!equalMeasurement(s.MinHeartRate, 130) || !equalMeasurement(s.Pace, 275) || !equalMeasurement(s.Speed, 3.5) || !equalMeasurement(s.Energy, 4.184) {
		t.Fatalf("recorded segment: %+v", s)
	}
	raw := callTraining[trainingmcp.Series](t, session, "get_activity_series", trainingmcp.SeriesInput{ActivityInput: id})
	if len(raw.StepCounts) != 3 || raw.StepCounts[0].Elapsed != 0 || raw.StepCounts[1].Elapsed != 2 ||
		raw.StepCounts[2].Elapsed != 4 || raw.Positions[0].Speed == nil || raw.Positions[1].Speed != nil ||
		!equalMeasurement(raw.Positions[0].Speed, 3.2) {
		t.Fatalf("raw series: %+v", raw)
	}
	window := callTraining[trainingmcp.Series](t, session, "get_activity_series", trainingmcp.SeriesInput{ActivityInput: id, Step: 3})
	if len(window.StepCounts) != 2 || window.StepCounts[0].Steps != 6 || window.StepCounts[0].SampleCount != 2 ||
		window.StepCounts[1].Steps != 3 || window.StepCounts[1].Elapsed != 4 {
		t.Fatalf("step bucket lost recorded counts: %+v", window.StepCounts)
	}
	distance := callTraining[trainingmcp.Series](t, session, "get_activity_series", trainingmcp.SeriesInput{ActivityInput: id, Axis: "distance_m", Step: 20})
	if len(distance.StepCounts) != 1 || distance.StepCounts[0].Steps != 9 || !equalMeasurement(distance.StepCounts[0].Distance, 0) {
		t.Fatalf("distance step bucket: %+v", distance.StepCounts)
	}
	other, err := parseHealthTraining([]byte(healthTrainingFixture), "other-workout")
	if err != nil || other.Recorded != nil || len(other.series(trainingmcp.SeriesInput{}).StepCounts) != 0 {
		t.Fatalf("absent metrics: %+v (%v)", other, err)
	}
}

func equalMeasurement(got *float64, want float64) bool {
	return got != nil && math.Abs(*got-want) < 1e-9
}

func TestTrainingZeppCadenceUsesTaggedStepRate(t *testing.T) {
	withCadence := strings.Replace(tcxTrainingFixture, `<AltitudeMeters>14</AltitudeMeters>`,
		`<AltitudeMeters>14</AltitudeMeters><Extensions><TPX xmlns="http://www.garmin.com/xmlschemas/ActivityExtension/v2"><RunCadence>168</RunCadence></TPX></Extensions>`, 1)
	tagged := strings.Replace(withCadence, "</Activity>", "<Notes>Source: Zepp Life cloud; sport type=1</Notes></Activity>", 1)
	for _, testcase := range []struct {
		content string
		expect  bool
	}{{tagged, true}, {withCadence, false}} {
		file := original{Data: []byte(testcase.content)}
		parsed, err := parseTCX(file, "")
		if err != nil {
			t.Fatal(err)
		}
		entry := parsed.Workouts[0]
		data, err := parseTrainingOriginal(file.Data, "tcx", relaySourceRow{Source: entry.Source, SourceID: entry.Key})
		if err != nil {
			t.Fatal(err)
		}
		samples := data.series(trainingmcp.SeriesInput{}).Positions
		if len(samples) != 3 || (testcase.expect && !equalMeasurement(samples[1].Cadence, 168)) ||
			(!testcase.expect && samples[1].Cadence != nil) {
			t.Fatalf("cadence sample: %+v", samples)
		}
	}
}

func TestTrainingTCXAndPaging(t *testing.T) {
	file := original{Data: []byte(tcxTrainingFixture)}
	parsed, err := parseTCX(file, "")
	if err != nil {
		t.Fatal(err)
	}
	data, err := parseTrainingOriginal(file.Data, "tcx", relaySourceRow{Source: "tcx", SourceID: parsed.Workouts[0].Key})
	if err != nil || data.DistanceSource != "device" || len(data.Positions) != 3 || *data.Positions[2].Distance != 300 ||
		len(data.HeartRate) != 1 || *data.HeartRate[0].Average != 145 || data.AvgHeartRate != nil {
		t.Fatalf("TCX training: %+v (%v)", data, err)
	}
	full := strings.Replace(tcxTrainingFixture,
		`<TotalTimeSeconds>100</TotalTimeSeconds><DistanceMeters>400</DistanceMeters>`,
		`<TotalTimeSeconds>200</TotalTimeSeconds><DistanceMeters>400</DistanceMeters><AverageHeartRateBpm><Value>151</Value></AverageHeartRateBpm>`, 1)
	complete, err := parseTrainingOriginal([]byte(full), "tcx", relaySourceRow{Source: "tcx", SourceID: parsed.Workouts[0].Key})
	if err != nil || complete.AvgHeartRate == nil || *complete.AvgHeartRate != 147 {
		t.Fatalf("two fully covered laps must produce a duration-weighted average of 147 bpm: %+v (%v)", complete, err)
	}
	points := make([]trainingmcp.Position, trainingmcp.SeriesPageSize+2)
	for i := range points {
		points[i].Elapsed = float64(i)
	}
	data.Positions = points
	page := data.series(trainingmcp.SeriesInput{})
	if len(page.Positions) != trainingmcp.SeriesPageSize || page.NextOffset == nil {
		t.Fatalf("first page: %d %v", len(page.Positions), page.NextOffset)
	}
	next := data.series(trainingmcp.SeriesInput{Offset: *page.NextOffset})
	if len(next.Positions) != 2 || next.NextOffset != nil || next.Positions[0].Elapsed != trainingmcp.SeriesPageSize {
		t.Fatalf("second page: %+v", next)
	}
	window := data.series(trainingmcp.SeriesInput{From: 10, To: trainingPositive(17), Step: 3})
	if len(window.Positions) != 3 || window.Positions[2].Elapsed != 16 {
		t.Fatal("exclusive end leaked samples")
	}
	_, err = parseTrainingOriginal(file.Data, "tcx", relaySourceRow{Source: "tcx", SourceID: "unlinked"})
	if err == nil {
		t.Fatal("unlinked workout was accepted")
	}
}

func TestManagedTrainingQueries(t *testing.T) {
	config, management, _ := managedForTest(t)
	management.MCPReadToken = testMCPToken
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, closeDB, err := newManaged(t.Context(), config, management, logger, false)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeDB)
	db, closeStore, err := openPostgres(t.Context(), management.DatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeStore)
	archive, err := newS3Archive(management)
	if err != nil {
		t.Fatal(err)
	}
	store := postgresStore{db: db, archive: archive}
	if err := store.ingestBody(t.Context(), []byte(healthTrainingFixture)); err != nil {
		t.Fatal(err)
	}
	if err := store.setActivityHidden(t.Context(), "private-short-run", true); err != nil {
		t.Fatal(err)
	}
	tcxID := seedArchivedTCX(t, store, original{Name: "training.tcx", Data: []byte(tcxTrainingFixture)})
	session := trainingClient(t, handler)
	input := trainingmcp.SearchInput{Kinds: []string{"run"}, Source: "health", From: "2025-04-02", To: "2025-04-04", MinDistance: 999, MinDuration: 300, Limit: 1}
	page := callTraining[trainingmcp.Page](t, session, "search_activities", input)
	if len(page.Activities) != 1 || page.Activities[0].ID != "private-short-run" || page.NextCursor == "" {
		t.Fatalf("first page: %+v", page)
	}
	input.Cursor = page.NextCursor
	next := callTraining[trainingmcp.Page](t, session, "search_activities", input)
	if len(next.Activities) != 1 || next.Activities[0].ID != "other-workout" || next.NextCursor != "" {
		t.Fatalf("next page: %+v", next)
	}
	detail := callTraining[trainingmcp.Activity](t, session, "get_activity", trainingmcp.ActivityInput{ActivityID: "private-short-run"})
	if detail.Source != "health" || detail.ExportSource != "health" || *detail.AvgHeartRate != 140 || *detail.Distance != 1200 || detail.Duration != 390 {
		t.Fatalf("detail: %+v", detail)
	}
	series := callTraining[trainingmcp.Series](t, session, "get_activity_series", trainingmcp.SeriesInput{ActivityInput: trainingmcp.ActivityInput{ActivityID: tcxID}})
	if len(series.HeartRate) != 1 || series.Source != "tcx" {
		t.Fatalf("TCX series: %+v", series)
	}
	for _, token := range []string{config.ReadToken, config.IngestToken, management.BootstrapToken} {
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		resp := httptest.NewRecorder()
		handler.ServeHTTP(resp, req)
		if resp.Code != http.StatusUnauthorized {
			t.Fatal(resp.Code)
		}
	}
	reader := trainingMCPStore{store, config.MaxBodyBytes, management.TCXLimit}
	if _, _, err := reader.loadTraining(t.Context(), "private-short-run", "zepp"); !errors.Is(err, trainingmcp.ErrSourceNotFound) {
		t.Fatalf("unlinked source: %v", err)
	}
	if err := db.Model(&relayActivityRow{}).Where("id = ?", "private-short-run").Update("deleted", true).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err := reader.loadTraining(t.Context(), "private-short-run", ""); !errors.Is(err, trainingmcp.ErrActivityNotFound) {
		t.Fatalf("deleted activity: %v", err)
	}
	input.Cursor = ""
	page = callTraining[trainingmcp.Page](t, session, "search_activities", input)
	if len(page.Activities) != 1 || page.Activities[0].ID != "other-workout" {
		t.Fatalf("deleted activity appeared: %+v", page)
	}
}

func TestTrainingMCPConfigurationAndInputErrors(t *testing.T) {
	env := func(key string) string {
		if key == "MCP_READ_TOKEN" {
			return testMCPToken
		}
		return ""
	}
	if _, err := ManagementFromEnv(env); err == nil {
		t.Fatal("filesystem mode silently accepted MCP configuration")
	}
	config := testConfig(t)
	for _, token := range []string{config.ReadToken, config.IngestToken, "two words", setupToken} {
		_, _, err := newManaged(t.Context(), config, ManagementConfig{MCPReadToken: token, BootstrapToken: setupToken}, slog.Default(), false)
		if err == nil || !strings.Contains(err.Error(), "MCP_READ_TOKEN") {
			t.Fatalf("expected distinct-token error: %v", err)
		}
	}
	for _, input := range []trainingmcp.SearchInput{{Source: "unknown"}, {Limit: 101}, {From: "2025-04-03", To: "2025-04-02"}, {Cursor: "broken"}, {MinDistance: -1}} {
		if !errors.Is(input.Validate(), trainingmcp.ErrInvalidQuery) {
			t.Fatalf("accepted search: %+v", input)
		}
	}
	for _, input := range []trainingmcp.SeriesInput{{Axis: "degree"}, {Step: -1}, {Offset: -1}} {
		if !errors.Is(input.Validate(), trainingmcp.ErrInvalidQuery) {
			t.Fatalf("accepted range: %+v", input)
		}
	}
}

func TestTrainingDeviceDistanceWithSparseGPS(t *testing.T) {
	const input = `{"workouts":[{"id":"distance-device","start":"2025-04-03T00:01:00Z",
	  "walkingAndRunningDistance":[
	   {"date":"2025-04-03T00:01:06Z","qty":8,"units":"m"},
	   {"date":"2025-04-03T00:01:00Z","qty":3,"units":"m"},
	   {"date":"2025-04-03T00:01:02Z","qty":0.004,"units":"km"},
	   {"date":"2025-04-03T00:01:05Z","qty":0,"units":"m"},
	   {"date":"bad","qty":500,"units":"m"}],
	  "route":[{"timestamp":"2025-04-03T00:01:03Z","latitude":1,"longitude":2,"altitude":10},
	           {"timestamp":"2025-04-03T00:01:06Z","latitude":1.001,"longitude":2,"altitude":15}],
	  "heartRateData":[{"date":"2025-04-03T00:01:05Z","Avg":140}]}]}`
	data, err := parseHealthTraining([]byte(input), "distance-device")
	if err != nil || data.DistanceSource != "device" || len(data.Positions) != 5 {
		t.Fatalf("device distance: %+v (%v)", data, err)
	}
	wantDistances := []*float64{trainingPositive(3), trainingPositive(7), nil, trainingPositive(7), trainingPositive(15)}
	for i, want := range wantDistances {
		got := data.Positions[i].Distance
		if (got == nil) != (want == nil) || (want != nil && *want != *got) {
			t.Fatalf("position %d distance got %v want %v", i, got, want)
		}
	}
	if data.Positions[4].Latitude == nil || data.Positions[0].Latitude != nil {
		t.Fatalf("distance-only sample incorrectly assigned coordinates: %+v", data.Positions)
	}
	series := data.series(trainingmcp.SeriesInput{Axis: "distance_m", From: 7})
	if len(series.Positions) != 3 || len(series.HeartRate) != 1 || *series.HeartRate[0].Distance != 7 {
		t.Fatalf("distance query: %+v", series)
	}
	zeroOnly := strings.ReplaceAll(input, `"qty":8`, `"qty":0`)
	zeroOnly = strings.ReplaceAll(zeroOnly, `"qty":3`, `"qty":0`)
	zeroOnly = strings.ReplaceAll(zeroOnly, `"qty":0.004`, `"qty":0`)
	data, err = parseHealthTraining([]byte(zeroOnly), "distance-device")
	if err != nil || data.DistanceSource != "gps_estimate" || len(data.Positions) != 2 {
		t.Fatalf("GPS fallback: %+v (%v)", data, err)
	}
}

func TestTrainingMCPSanitizesStorageErrors(t *testing.T) {
	mux := http.NewServeMux()
	repo := mockTrainingRepository{err: errors.New("private object store details")}
	mountTrainingMCP(mux, testMCPToken, repo, slog.New(slog.NewTextHandler(io.Discard, nil)))
	session := trainingClient(t, mux)
	for _, name := range []string{"get_activity_series", "get_activity"} {
		for _, args := range []trainingmcp.ActivityInput{{ActivityID: "one"}, {ActivityID: " "}} {
			result, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
			if err != nil || !result.IsError {
				t.Fatalf("%s invalid result: %v (%v)", name, result, err)
			}
			if len(result.Content) == 0 {
				t.Fatal("missing tool error text")
			}
			content, ok := result.Content[0].(*mcp.TextContent)
			if !ok {
				t.Fatalf("unexpected tool error: %#v", result.Content)
			}
			message := content.Text
			if strings.Contains(message, "private object store details") || (args.ActivityID == "one" && !strings.Contains(message, "currently unavailable")) {
				t.Fatalf("%s exposed unexpected result: %s", name, message)
			}
		}
	}
	_, err := parseTrainingOriginal([]byte("<bad>"), "tcx", relaySourceRow{})
	if err == nil {
		t.Fatal("malformed TCX accepted")
	}
	_, err = parseHealthTraining([]byte(healthTrainingFixture), "unlinked")
	if err == nil {
		t.Fatal("unlinked workout accepted")
	}
}

func TestTrainingSeriesCoordinatesAndHillAlignment(t *testing.T) {
	distanceZero := 0.0
	data := trainingOriginal{
		Source: "tcx",
		Positions: []trainingmcp.Position{
			{Elapsed: 0, Distance: &distanceZero, Altitude: trainingPositive(100), Latitude: trainingPositive(1), Longitude: trainingPositive(2)},
			{Elapsed: 5, Distance: trainingPositive(50), Altitude: trainingPositive(104)},
			{Elapsed: 10, Distance: trainingPositive(100), Altitude: trainingPositive(108)},
			{Elapsed: 30, Distance: trainingPositive(200), Altitude: trainingPositive(115)},
		},
		HeartRate: []trainingmcp.HeartRate{
			{Elapsed: 2, Average: trainingPositive(130)},
			{Elapsed: 8, Average: trainingPositive(155)},
			{Elapsed: 18, Average: trainingPositive(165)},
		},
	}
	options := trainingmcp.SeriesInput{Axis: "distance_m", IncludeGPS: true}
	out := data.series(options)
	if out.CoordinateSystem != "unknown" {
		t.Fatalf("unverified TCX datum = %q", out.CoordinateSystem)
	}
	if len(out.HeartRate) != 2 || *out.HeartRate[0].Distance != 20 || *out.HeartRate[1].Distance != 80 ||
		out.HeartRate[1].Elapsed != 8 || *out.HeartRate[1].Average != 155 ||
		*out.Positions[2].Altitude-*out.Positions[0].Altitude != 8 {
		t.Fatalf("hill series lost altitude or heart-rate alignment: %+v", out)
	}
	options.From = 50
	out = data.series(options)
	if out.CoordinateSystem != "" || len(out.HeartRate) != 1 {
		t.Fatalf("distance window should omit datum when it has no coordinates: %+v", out)
	}
}
