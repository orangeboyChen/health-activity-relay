package trainingmcp

import (
	"math"
	"slices"
	"sort"
)

// SelectSeries aligns independently timed streams and applies the requested range and page.
func SelectSeries(data Series, in SeriesInput) Series {
	series := Series{Source: data.Source, Started: data.Started, DistanceSource: data.DistanceSource}
	positions := selectTrainingSamples(data.Positions, in, func(p Position) (float64, *float64) {
		return p.Elapsed, p.Distance
	}, nil)
	hr, steps := data.HeartRate, data.StepCounts
	if in.Axis == "distance_m" {
		hr, steps = slices.Clone(hr), slices.Clone(steps)
		positionsWithDistance := make([]Position, 0, len(data.Positions))
		for _, p := range data.Positions {
			if p.Distance != nil {
				positionsWithDistance = append(positionsWithDistance, p)
			}
		}
		for i := range hr {
			hr[i].Distance = distanceAtTime(positionsWithDistance, hr[i].Elapsed)
		}
		for i := range steps {
			steps[i].Distance = distanceAtTime(positionsWithDistance, steps[i].Elapsed)
		}
	}
	heart := selectTrainingSamples(hr, in, func(h HeartRate) (float64, *float64) {
		return h.Elapsed, h.Distance
	}, nil)
	counts := selectTrainingSamples(steps, in, func(s StepCount) (float64, *float64) {
		return s.Elapsed, s.Distance
	}, func(bucket *StepCount, sample StepCount) {
		bucket.Steps += sample.Steps
		bucket.SampleCount += sample.SampleCount
	})
	series.StepCounts = samplePage(counts, in.Offset)
	series.Positions = append([]Position{}, samplePage(positions, in.Offset)...)
	series.HeartRate = append([]HeartRate{}, samplePage(heart, in.Offset)...)
	if !in.IncludeGPS {
		for i := range series.Positions {
			series.Positions[i].Latitude, series.Positions[i].Longitude, series.Positions[i].HorizontalAccuracy = nil, nil, nil
		}
	} else if slices.ContainsFunc(series.Positions, func(p Position) bool { return p.Latitude != nil }) {
		series.CoordinateSystem = "unknown"
		if data.Source == "health" {
			// Health Auto Export reads HealthKit routes, whose CLLocation
			// coordinates use the WGS 84 reference frame.
			series.CoordinateSystem = "wgs84"
		}
	}
	if next := in.Offset + SeriesPageSize; next < max(len(positions), len(heart), len(counts)) {
		series.NextOffset = &next
	}
	return series
}

func samplePage[T any](items []T, offset int) []T {
	return items[min(offset, len(items)):min(offset+SeriesPageSize, len(items))]
}

func selectTrainingSamples[T any](items []T, in SeriesInput, coordinates func(T) (float64, *float64), merge func(*T, T)) []T {
	result := make([]T, 0, min(len(items), SeriesPageSize))
	lastBucket := -1.0
	for _, item := range items {
		value, distance := coordinates(item)
		if in.Axis == "distance_m" {
			if distance == nil {
				continue
			}
			value = *distance
		}
		if value < in.From || (in.To != nil && value >= *in.To) {
			continue
		}
		if in.Step > 0 {
			bucket := math.Floor((value - in.From) / in.Step)
			if bucket == lastBucket {
				if merge != nil {
					merge(&result[len(result)-1], item)
				}
				continue
			}
			lastBucket = bucket
		}
		result = append(result, item)
	}
	return result
}

func distanceAtTime(points []Position, elapsed float64) *float64 {
	i := sort.Search(len(points), func(i int) bool { return points[i].Elapsed >= elapsed })
	if i < len(points) && points[i].Elapsed == elapsed {
		return points[i].Distance
	}
	if i == 0 || i == len(points) || points[i].Elapsed-points[i-1].Elapsed > 10 {
		return nil
	}
	a, b := points[i-1], points[i]
	value := *a.Distance + (*b.Distance-*a.Distance)*(elapsed-a.Elapsed)/(b.Elapsed-a.Elapsed)
	return &value
}
