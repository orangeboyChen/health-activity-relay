package relay

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestBlogFeedDropsPrivateFieldsAndPreservesLocalDayOrder(t *testing.T) {
	raw := []byte(`{"updatedAt":"2026-04-02T10:13:59Z","activities":[
		{"id":"zepp-20260401T170000Z-workout","date":"2026-04-01T17:00:00Z","kind":"workout","title":"Tennis","source":"zepp","deviceName":"Example watch","temperatureCelsius":20,"airQualityIndex":0,"distanceKm":1,"durationMinutes":25,"route":[[114.1,22.5]],"heartRateBpm":[120,125],"notes":"private note","bestEfforts":{"5k":1200,"timestamp":987654321}},
		{"id":"timestamp-20260401T160000Z","date":"2026-04-01T16:00:00Z","kind":"hike","ascentMeters":60,"deviceName":"private device","title":"private session title","placeEn":"unneeded English place","distanceKm":3,"durationMinutes":45,"route":[],"city":{"name":"Example","nameEn":"unneeded English city","longitude":114,"latitude":22,"address":"private address"}},
		{"id":"earlier-20260401T155900Z","date":"2026-04-01T15:59:00Z","kind":"run","distanceKm":3,"durationMinutes":15,"route":[],"ascentMeters":22,"bestEfforts":{"5k":1200,"timestamp":987654321}}
	]}`)
	key := []byte("example private key")
	body, err := blogFeedJSON(raw, key)
	if err != nil {
		t.Fatal(err)
	}
	var feed blogFeed
	if err := json.Unmarshal(body, &feed); err != nil || len(feed.Activities) != 3 {
		t.Fatalf("unexpected public feed: %+v %v", feed, err)
	}
	later, first, previous := feed.Activities[0], feed.Activities[1], feed.Activities[2]
	if later.Date != "2026-04-02" || later.DayOrder != 2 || first.Date != later.Date || first.DayOrder != 1 ||
		previous.Date != "2026-04-01" || previous.DayOrder != 1 {
		t.Fatalf("wrong Shanghai dates or day order: %+v", feed)
	}
	if later.ID != blogActivityID(key, "zepp-20260401T170000Z-workout") || later.ID == first.ID ||
		later.Title != "Tennis" || later.DeviceName != "Example watch" || later.AirQualityIndex == nil ||
		*later.AirQualityIndex != 0 || len(later.BestEfforts) != 0 || len(later.Route) != 1 ||
		first.City == nil || first.City.Name != "Example" || first.AscentMeters == nil ||
		*first.AscentMeters != 60 || previous.AscentMeters != nil || previous.BestEfforts["5k"] != 1200 {
		t.Fatalf("missing data required by the blog: %+v", later)
	}
	for _, secret := range []string{"T17:00:00Z", "updatedAt", "private", "heartRateBpm", "timestamp", "20260401T", "notes", "placeEn", "nameEn", "unneeded English", "longitude", "latitude"} {
		if bytes.Contains(body, []byte(secret)) {
			t.Fatalf("public feed contains %q: %s", secret, body)
		}
	}
	if _, err := blogFeedJSON([]byte("invalid"), key); err == nil {
		t.Fatal("expected malformed source JSON to fail closed")
	}
}
