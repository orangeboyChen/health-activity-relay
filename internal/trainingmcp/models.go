package trainingmcp

import "time"

type Page struct {
	Activities []Activity `json:"activities"`
	NextCursor string     `json:"next_cursor,omitempty"`
}

type Activity struct {
	ID             string           `json:"activity_id"`
	Kind           string           `json:"kind"`
	Started        time.Time        `json:"started_at"`
	Title          string           `json:"title,omitempty"`
	Source         string           `json:"source,omitempty"`
	ExportSource   string           `json:"export_source,omitempty"`
	Distance       *float64         `json:"distance_m"`
	Duration       float64          `json:"duration_s"`
	Ascent         *float64         `json:"ascent_m"`
	ElapsedSeconds *float64         `json:"elapsed_s,omitempty"`
	AvgHeartRate   *float64         `json:"avg_heart_rate_bpm,omitempty"`
	MaxHeartRate   *float64         `json:"max_heart_rate_bpm,omitempty"`
	Splits         []Split          `json:"splits,omitempty"`
	Segments       []Split          `json:"segments,omitempty"`
	Recorded       *RecordedMetrics `json:"recorded_metrics,omitempty"`
	PauseEvents    []PauseEvent     `json:"pause_events,omitempty"`
}

type Split struct {
	StartSeconds    *float64 `json:"start_s,omitempty"`
	EndSeconds      *float64 `json:"end_s,omitempty"`
	TargetDistance  *float64 `json:"target_distance_m,omitempty"`
	Distance        *float64 `json:"distance_m"`
	ActiveSeconds   *float64 `json:"active_s"`
	ElapsedSeconds  *float64 `json:"elapsed_s"`
	ReportedSeconds *float64 `json:"reported_s,omitempty"`
	AvgHeartRate    *float64 `json:"avg_heart_rate_bpm"`
	MaxHeartRate    *float64 `json:"max_heart_rate_bpm"`
	MinHeartRate    *float64 `json:"min_heart_rate_bpm,omitempty"`
	Speed           *float64 `json:"speed_mps,omitempty"`
	Pace            *float64 `json:"pace_s_per_km,omitempty"`
	Energy          *float64 `json:"active_energy_kj,omitempty"`
}

type Position struct {
	Elapsed            float64  `json:"elapsed_s"`
	Distance           *float64 `json:"distance_m"`
	Altitude           *float64 `json:"altitude_m"`
	AltitudeAccuracy   *float64 `json:"vertical_accuracy_m,omitempty"`
	Speed              *float64 `json:"speed_mps,omitempty"`
	Cadence            *float64 `json:"cadence_spm,omitempty"`
	Latitude           *float64 `json:"latitude,omitempty"`
	Longitude          *float64 `json:"longitude,omitempty"`
	HorizontalAccuracy *float64 `json:"horizontal_accuracy_m,omitempty"`
}

type HeartRate struct {
	Elapsed  float64  `json:"elapsed_s"`
	Distance *float64 `json:"distance_m,omitempty"`
	Average  *float64 `json:"avg_bpm"`
	Minimum  *float64 `json:"min_bpm"`
	Maximum  *float64 `json:"max_bpm"`
}

type StepCount struct {
	Elapsed     float64  `json:"elapsed_s"`
	Distance    *float64 `json:"distance_m,omitempty"`
	Steps       float64  `json:"steps"`
	SampleCount int      `json:"sample_count"`
}

type RecordedMetrics struct {
	Cadence    *float64 `json:"avg_cadence_spm,omitempty"`
	TotalSteps *float64 `json:"total_steps,omitempty"`
	Speed      *float64 `json:"speed_mps,omitempty"`
	Energy     *float64 `json:"active_energy_kj,omitempty"`
	Effort     *float64 `json:"apple_effort_score,omitempty"`
}

type PauseEvent struct {
	Kind    string  `json:"kind"`
	Elapsed float64 `json:"elapsed_s"`
}

type Series struct {
	Source           string      `json:"source"`
	Started          time.Time   `json:"started_at"`
	DistanceSource   string      `json:"distance_source,omitempty"`
	CoordinateSystem string      `json:"coordinate_system,omitempty" jsonschema:"Horizontal coordinate reference for GPS positions: wgs84 or unknown"`
	Positions        []Position  `json:"positions"`
	HeartRate        []HeartRate `json:"heart_rate"`
	StepCounts       []StepCount `json:"step_count,omitempty"`
	NextOffset       *int        `json:"next_offset,omitempty"`
}
