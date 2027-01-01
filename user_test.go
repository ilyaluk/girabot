package main

import (
	"context"
	"io"
	"net/http"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/ilyaluk/girabot/internal/gira"
)

// telegramStub answers every call and hands it to onCall, if set.
type telegramStub struct {
	onCall func(method, body string)
}

func (s telegramStub) RoundTrip(r *http.Request) (*http.Response, error) {
	if s.onCall != nil {
		sent, _ := io.ReadAll(r.Body)
		s.onCall(path.Base(r.URL.Path), string(sent))
	}
	body := `{"ok":true,"result":{"message_id":200,"chat":{"id":1}}}`
	return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func testServer(t *testing.T, u User) *server {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&User{}, &Token{}); err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&u).Error; err != nil {
		t.Fatal(err)
	}
	bot, err := tele.NewBot(tele.Settings{Offline: true, Client: &http.Client{Transport: telegramStub{}}})
	if err != nil {
		t.Fatal(err)
	}
	return &server{
		db: db, bot: bot,
		sessionSources:     map[int64]*sessionSource{},
		activeTripsCancels: map[int64]context.CancelFunc{},
		riderLocks:         map[int64]*sync.Mutex{},
	}
}

func (s *server) testUser(t *testing.T) User {
	t.Helper()
	var u User
	if err := s.db.First(&u, 1).Error; err != nil {
		t.Fatal(err)
	}
	return u
}

func (s *server) testTap(t *testing.T, messageID int, data string) *customContext {
	t.Helper()
	u := s.testUser(t)
	c, cancel := s.newCustomContext(s.bot.NewContext(tele.Update{Callback: &tele.Callback{
		ID: "1", Data: data, Sender: &tele.User{ID: 1},
		Message: &tele.Message{ID: messageID, Chat: &tele.Chat{ID: 1}},
	}}), &u)
	t.Cleanup(cancel)
	return c
}

func ratedUser() User {
	return User{
		ID: 1, State: UserStateLoggedIn, CurrentTripCode: "10", CurrentTripBike: "E1",
		RateMessageID: "101", CurrentTripRateAwaiting: true,
		CurrentTripRating: gira.TripRating{Rating: 2},
	}
}

func TestParallelReasonTaps(t *testing.T) {
	s := testServer(t, ratedUser())
	tap := ratingHandler((*customContext).handleRateReason)

	var wg sync.WaitGroup
	for _, reason := range gira.RatingReasons {
		// every handler has read the user before any of them saves it
		c := s.testTap(t, 101, reason.Code)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := tap(c); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()

	if got := s.testUser(t).CurrentTripRating.Reasons; len(got) != len(gira.RatingReasons) {
		t.Errorf("lost taps, got %q", got)
	}
}

func TestStaleRatingMessage(t *testing.T) {
	s := testServer(t, ratedUser())
	if err := ratingHandler((*customContext).handleRateStar)(s.testTap(t, 99, "5")); err != nil {
		t.Fatal(err)
	}
	if got := s.testUser(t).CurrentTripRating.Rating; got != 2 {
		t.Errorf("an old message changed the rating to %d", got)
	}
}

func TestSubmitRunsOnce(t *testing.T) {
	s := testServer(t, ratedUser())
	n := 0
	submit := ratingHandler(func(c *customContext) error {
		n++ // guarded by the rider lock
		c.resetRating()
		c.user.CurrentTripCode = ""
		return nil
	})
	var wg sync.WaitGroup
	for range 5 {
		c := s.testTap(t, 101, "")
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := submit(c); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if n != 1 {
		t.Errorf("submitted %d times", n)
	}
}

// A trip started with the last one unrated must not inherit its rating, and has
// to be picked up again after a restart.
func TestNewTripDropsOldRating(t *testing.T) {
	u := ratedUser()
	u.State = UserStateWaitingForRateComment
	u.CurrentTripMessageID = "150"
	s := testServer(t, u)
	slow := s.testTap(t, 1, "") // a handler that started before the trip did

	ch := make(chan gira.TripUpdate, 1)
	ch <- gira.TripUpdate{Code: "11", Bike: "E2"}
	close(ch)
	if err := s.testTap(t, 150, "").waitForTripStart(context.Background(), ch); err != nil {
		t.Fatal(err)
	}

	slow.user.LastSelectedBikeCb = "x"
	if err := slow.save(); err != nil {
		t.Fatal(err)
	}

	got := s.testUser(t)
	if got.CurrentTripCode != "11" || got.CurrentTripBike != "E2" || got.LastSelectedBikeCb != "x" {
		t.Errorf("trip not saved: %+v", got)
	}
	if got.CurrentTripRateAwaiting || got.RateMessageID != "" || got.CurrentTripRating.Rating != 0 || got.State != UserStateLoggedIn {
		t.Errorf("old rating survived: %+v", got)
	}
}

func TestTripEndMessages(t *testing.T) {
	end := time.Date(2026, 12, 31, 12, 10, 0, 0, time.UTC)
	trip := gira.TripUpdate{Code: "10", Bike: "E1", Finished: true, StartDate: end.Add(-10 * time.Minute), EndDate: end}
	pending, detailed := trip, trip
	pending.DetailsPending = true
	detailed.Distance = 2990

	for _, tt := range []struct {
		name    string
		updates []gira.TripUpdate
		want    string
	}{
		{"with details", []gira.TripUpdate{detailed}, "3.0 km"},
		{"details never came", nil, "10:00"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			u := ratedUser()
			u.RateMessageID, u.CurrentTripRateAwaiting, u.CurrentTripMessageID = "", false, "150"
			s := testServer(t, u)

			ch := make(chan gira.TripUpdate)
			var calls []string
			var last string
			bot, err := tele.NewBot(tele.Settings{Offline: true, Client: &http.Client{Transport: telegramStub{func(method, body string) {
				calls, last = append(calls, method), body
				if len(calls) == 1 && (!strings.Contains(body, "Trip ended") || !strings.Contains(body, "shortly")) {
					t.Errorf("first message: %s", body)
				}
				if len(calls) == 3 { // the rating was asked for, only now let the details in
					go func() {
						for _, u := range tt.updates {
							ch <- u
						}
						close(ch)
					}()
				}
			}}}})
			if err != nil {
				t.Fatal(err)
			}
			s.bot = bot

			if err := s.testTap(t, 150, "").finishTrip(pending, ch); err != nil {
				t.Fatal(err)
			}
			if want := []string{"sendMessage", "deleteMessage", "sendMessage", "editMessageText"}; !slices.Equal(calls, want) {
				t.Errorf("calls = %v", calls)
			}
			if !strings.Contains(last, tt.want) || strings.Contains(last, "shortly") {
				t.Errorf("last edit: %s", last)
			}
			if got := s.testUser(t); got.FinishedTrips != 1 || !got.CurrentTripRateAwaiting || got.CurrentTripMessageID != "" {
				t.Errorf("user: %+v", got)
			}
		})
	}
}
