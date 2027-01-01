package gira

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ilyaluk/girabot/internal/firestore"
	"github.com/ilyaluk/girabot/internal/vaimoo"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type staticSession struct{}

func (staticSession) Session(bool) (*vaimoo.Session, error) {
	return &vaimoo.Session{AccessToken: "token", UserID: 1}, nil
}

func testClient(handle func(r *http.Request) (int, string)) *Client {
	httpc := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := handle(r)
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	})}
	c := New(httpc, staticSession{})
	c.fs = firestore.New(httpc, "test", "test")
	return c
}

func TestRateTripPayload(t *testing.T) {
	var got map[string]any
	c := testClient(func(r *http.Request) (int, string) {
		if r.URL.Path != "/user-feedback" {
			t.Errorf("unexpected request to %s", r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Error(err)
		}
		return 200, `{}`
	})

	err := c.RateTrip(context.Background(), "123", "E0980", TripRating{Rating: 2, Reasons: []string{"saddle", "brakes"}})
	if err != nil {
		t.Fatal(err)
	}
	if got["geoFenceId"] != 1084.0 || got["tripId"] != 123.0 || got["vehicleVisualId"] != "E0980" {
		t.Errorf("payload = %v", got)
	}
	if _, err := time.Parse("2006-01-02T15:04:05.000", fmt.Sprint(got["createDate"])); err != nil {
		t.Error(err)
	}
	if want := []any{"Braking issue", "Saddle issue", ""}; !reflect.DeepEqual(got["comment"], want) {
		t.Errorf("comment = %q, want %q", got["comment"], want)
	}
}

func TestFeedbackComment(t *testing.T) {
	tests := []struct {
		name   string
		rating TripRating
		want   []string
	}{
		{"bare", TripRating{Rating: 5}, []string{""}},
		{"comment only", TripRating{Rating: 5, Comment: " nice "}, []string{"", "nice"}},
		{"reason and comment", TripRating{Rating: 1, Reasons: []string{"dirty"}, Comment: "mud"}, []string{"Dirty vehicle", "mud"}},
		{"reasons dropped from a good rating", TripRating{Rating: 4, Reasons: []string{"dirty"}}, []string{""}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.rating.feedbackComment(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestToggleReason(t *testing.T) {
	var r TripRating
	r.ToggleReason("gears")
	r.ToggleReason("brakes")
	r.ToggleReason("nonsense")
	r.ToggleReason("gears")
	if want := []string{"brakes"}; !reflect.DeepEqual(r.Reasons, want) {
		t.Errorf("Reasons = %q, want %q", r.Reasons, want)
	}
}

func TestFinishedTripWaitsForRecord(t *testing.T) {
	old := finishedTripDelays
	finishedTripDelays = []time.Duration{0, 0, 0}
	defer func() { finishedTripDelays = old }()

	const filed = `{"tripId":123,"startDate":"2026-12-31T12:00:00","endDate":"2026-12-31T12:10:00","coveredDistanceInMeters":2990,"tripCost":1.5}`
	tests := []struct {
		name         string
		answers      []string // the last one repeats; empty means not found
		wantRequests int
		wantDistance float64
	}{
		{"already filed", []string{filed}, 1, 2990},
		{"filed later", []string{"", `{"tripId":123}`, filed}, 3, 2990},
		{"never filed", []string{""}, 4, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := 0
			c := testClient(func(r *http.Request) (int, string) {
				if r.URL.Path != "/trip/trip-details/123" {
					t.Errorf("unexpected request to %s", r.URL.Path)
				}
				body := tt.answers[min(n, len(tt.answers)-1)]
				n++
				if body == "" {
					return 404, `{}`
				}
				return 200, body
			})
			got := c.withDetails(context.Background(), TripUpdate{Code: "123", Bike: "E1", Finished: true, EndDate: time.Now()})
			if n != tt.wantRequests || got.Distance != tt.wantDistance {
				t.Errorf("requests = %d, distance = %v", n, got.Distance)
			}
			if !got.Finished || got.Code != "123" || got.Bike != "E1" || got.EndDate.IsZero() {
				t.Errorf("incomplete update: %+v", got)
			}
		})
	}
}

func TestTripEndIsReportedBeforeDetails(t *testing.T) {
	release := make(chan struct{})
	c := testClient(func(r *http.Request) (int, string) {
		if r.URL.Path != "/trip/trip-details/123" {
			return 200, `{}` // no active trip
		}
		<-release
		return 200, `{"tripId":123,"startDate":"2026-12-31T12:00:00","endDate":"2026-12-31T12:10:00","coveredDistanceInMeters":2990}`
	})

	ch := c.WatchTrip(context.Background(), "", "123")
	select {
	case first := <-ch:
		if !first.Finished || !first.DetailsPending || first.Code != "123" {
			t.Errorf("first update: %+v", first)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the end waited for the details")
	}

	close(release)
	if got := <-ch; !got.Finished || got.DetailsPending || got.Distance != 2990 {
		t.Errorf("second update: %+v", got)
	}
	if _, ok := <-ch; ok {
		t.Error("channel still open")
	}
}

func TestFinishedTripKeepsPartialRecord(t *testing.T) {
	old := finishedTripDelays
	finishedTripDelays = []time.Duration{0, 0}
	defer func() { finishedTripDelays = old }()

	n := 0
	c := testClient(func(*http.Request) (int, string) {
		if n++; n == 1 {
			return 200, `{"tripId":123,"startDate":"2026-12-31T12:00:00","endDate":"2026-12-31T12:03:00","tripCost":1.25}`
		}
		return 404, `{}`
	})
	got := c.withDetails(context.Background(), TripUpdate{Code: "123", Bike: "E1", Finished: true, EndDate: time.Now()})
	if got.Cost != 1.25 || got.PrettyDuration() != "03:00" {
		t.Errorf("lost the first record: %+v", got)
	}
}

func TestBikeAvailable(t *testing.T) {
	dock, noDock := "01", ""
	bike := innerBike{CommunicationId: "132E07360C", IsAvaliable: true}
	for _, tt := range []struct {
		dock *string
		want bool
	}{{&dock, true}, {&noDock, false}, {nil, false}} {
		bike.DockingPointVisualId = tt.dock
		if got := bike.available(); got != tt.want {
			t.Errorf("available() = %v, want %v", got, tt.want)
		}
	}
}

// Trip 123 was being watched when the rider turned up on trip 124.
func TestWatchEndsReplacedTrip(t *testing.T) {
	c := testClient(func(r *http.Request) (int, string) {
		if r.URL.Path == "/trip/trip-details/123" {
			return 200, `{"tripId":123,"startDate":"2026-12-31T12:00:00","endDate":"2026-12-31T12:10:00","coveredDistanceInMeters":2990}`
		}
		return 200, `{"activeTripId":124}`
	})
	var got []TripUpdate
	for u := range c.WatchTrip(context.Background(), "", "123") {
		got = append(got, u)
	}
	if len(got) != 2 || got[0].Code != "123" || !got[0].Finished || got[1].Code != "123" || got[1].Distance != 2990 {
		t.Errorf("updates: %+v", got)
	}
}

// The bike shows the end of a trip first. The trip endpoint is asked right then,
// and not each time the bike is looked at.
func TestWatchFollowsBike(t *testing.T) {
	oldActive, oldBike := tripActiveInterval, bikeInterval
	tripActiveInterval, bikeInterval = time.Minute, 5*time.Millisecond
	defer func() { tripActiveInterval, bikeInterval = oldActive, oldBike }()

	var bikeReads, tripPolls int
	c := testClient(func(r *http.Request) (int, string) {
		switch {
		case r.URL.Host == "firestore.googleapis.com":
			bikeReads++
			if bikeReads < 5 {
				return 200, `[{"document":{"fields":{"TripVehicleState":{"stringValue":"UNLOCKED"},"TripId":{"integerValue":"123"}}}}]`
			}
			return 200, `[{"document":{"fields":{"TripVehicleState":{"stringValue":"LOCKED"},"TripId":{"nullValue":null}}}}]`
		case r.URL.Path == "/trip/trip-details/123":
			return 200, `{"tripId":123,"startDate":"2026-12-31T12:00:00","endDate":"2026-12-31T12:10:00","coveredDistanceInMeters":2990}`
		}
		tripPolls++
		if bikeReads < 5 {
			return 200, `{"activeTripId":123}`
		}
		return 200, `{"activeTripId":null}`
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var got []TripUpdate
	for u := range c.WatchTrip(ctx, "E0980", "") {
		got = append(got, u)
	}
	if len(got) != 3 || got[0].Finished || !got[1].Finished || !got[1].DetailsPending {
		t.Errorf("updates: %+v", got)
	}
	if tripPolls != 2 {
		t.Errorf("asked about the trip %d times, want 2", tripPolls)
	}
}
