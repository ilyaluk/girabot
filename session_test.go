package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"

	"github.com/ilyaluk/girabot/internal/gira"
	"github.com/ilyaluk/girabot/internal/vaimoo"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testSession(name string, uid int64) *vaimoo.Session {
	return &vaimoo.Session{AccessToken: name, RefreshToken: name, UserID: uid, Expiry: time.Now().Add(time.Hour)}
}

// A refresh of the old account's session ends after the rider logged in to
// another one. Neither its outcome nor its session may replace the new login.
func TestLoginDuringRefusedRefresh(t *testing.T) {
	s := testServer(t, ratedUser())
	started, release := make(chan struct{}), make(chan struct{})
	s.auth = vaimoo.New(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		close(started)
		<-release
		return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{}`)), Request: r}, nil
	})})
	src := s.getSessionSource(1)
	if _, err := src.login(testSession("old", 1)); err != nil {
		t.Fatal(err)
	}

	refreshed := make(chan error)
	go func() {
		_, err := src.Session(true)
		refreshed <- err
	}()
	<-started

	type result struct {
		switched bool
		err      error
	}
	loggedIn := make(chan result)
	go func() {
		switched, err := src.login(testSession("new", 2))
		loggedIn <- result{switched, err}
	}()
	select {
	case <-loggedIn:
		t.Error("the login did not wait for the refresh")
	case <-time.After(50 * time.Millisecond):
	}
	close(release)

	if err := <-refreshed; !errors.Is(err, vaimoo.ErrInvalidRefreshToken) {
		t.Errorf("refresh: %v", err)
	}
	if res := <-loggedIn; res.err != nil || !res.switched {
		t.Errorf("login: %+v", res)
	}
	if src.dropRefused() {
		t.Error("dropped the new session")
	}
	if got, err := src.Session(false); err != nil || got.AccessToken != "new" {
		t.Errorf("session = %v, %v", got, err)
	}
}

func TestDropRefusedSession(t *testing.T) {
	s := testServer(t, ratedUser())
	src := s.getSessionSource(1)
	if _, err := src.login(testSession("old", 1)); err != nil {
		t.Fatal(err)
	}
	if src.dropRefused() {
		t.Error("dropped a session nobody refused")
	}
	src.refused = "old"
	if !src.dropRefused() {
		t.Error("kept a refused session")
	}
	if _, err := src.Session(false); !errors.Is(err, gira.ErrNotLoggedIn) {
		t.Errorf("err = %v", err)
	}
}

func TestPasswordStaysOutOfAlerts(t *testing.T) {
	const secret = "hunter2secret"
	u := ratedUser()
	u.State = UserStateWaitingForPassword
	s := testServer(t, u)

	var sent []string
	bot, err := tele.NewBot(tele.Settings{Offline: true, Client: &http.Client{Transport: telegramStub{func(_, body string) {
		sent = append(sent, body)
	}}}})
	if err != nil {
		t.Fatal(err)
	}
	s.bot = bot

	tc := bot.NewContext(tele.Update{Message: &tele.Message{
		ID: 5, Text: secret, Sender: &tele.User{ID: 1}, Chat: &tele.Chat{ID: 1},
	}})
	err = s.addCustomContext(func(c tele.Context) error {
		c.(*customContext).user.State = UserStateLoggedIn
		return errors.New("sending the help failed")
	})(tc)
	s.onError(err, tc)

	all := strings.Join(sent, "\n")
	if !strings.Contains(all, "password") || strings.Contains(all, secret) {
		t.Errorf("sent: %s", all)
	}
}

func TestGetActionHidesText(t *testing.T) {
	s := testServer(t, ratedUser())
	for text, want := range map[string]string{
		"420": "420", "/status": "/status", btnFavorites.Text: btnFavorites.Text,
		"hunter2": "<text>", "1234567": "<text>", "/debugx 1": "<text>", "": "<no text>",
	} {
		c := s.bot.NewContext(tele.Update{Message: &tele.Message{Text: text, Sender: &tele.User{ID: 1}}})
		if got := getAction(c, User{State: UserStateLoggedIn}); got != want {
			t.Errorf("%q: got %q, want %q", text, got, want)
		}
	}
}

func TestCheckUpdateID(t *testing.T) {
	s := &server{}
	for i, tt := range []struct {
		id   int
		want bool
	}{{102, true}, {101, true}, {92, true}, {102, false}, {101, false}, {7, true}} {
		if got := s.checkUpdateID(tele.Update{ID: tt.id}); got != tt.want {
			t.Errorf("step %d, update %d: got %v", i, tt.id, got)
		}
	}
	for i := range 2 * maxRecentUpdateIDs {
		s.checkUpdateID(tele.Update{ID: 1000 + i})
	}
	if n := len(s.recentUpdateIDs); n != maxRecentUpdateIDs {
		t.Errorf("remembers %d updates", n)
	}
}

func TestParallelFavorites(t *testing.T) {
	u := ratedUser()
	u.Favorites = map[gira.StationSerial]string{}
	s := testServer(t, u)

	var taps []*customContext
	for _, serial := range []string{"1", "2"} {
		c := s.testTap(t, 7, serial)
		c.Message().ReplyMarkup = &tele.ReplyMarkup{InlineKeyboard: [][]tele.InlineButton{{}}}
		taps = append(taps, c)
	}
	for _, c := range taps {
		if err := c.handleAddFavorite(); err != nil {
			t.Fatal(err)
		}
	}
	if got := s.testUser(t).Favorites; len(got) != 2 {
		t.Errorf("favorites = %v", got)
	}
}

func TestRatingTapDuringLogin(t *testing.T) {
	s := testServer(t, ratedUser())
	tap := s.testTap(t, 101, "")
	s.db.Model(&User{ID: 1}).Update("state", UserStateWaitingForEmail)

	if err := ratingHandler((*customContext).handleRateAddText)(tap); err != nil {
		t.Fatal(err)
	}
	if got := s.testUser(t).State; got != UserStateWaitingForEmail {
		t.Errorf("state = %v", got)
	}
}

// A new unlock cancels the old watch while that one waits for the rider's lock.
func TestSupersededWatchChangesNothing(t *testing.T) {
	u := ratedUser()
	u.CurrentTripMessageID = "200"
	s := testServer(t, u)
	c := s.testTap(t, 150, "")
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan gira.TripUpdate, 1)
	ch <- gira.TripUpdate{Code: "9", Bike: "E9"}

	mu := s.riderLock(1)
	mu.Lock()
	done := make(chan error)
	go func() { done <- c.waitForTripStart(ctx, ch) }()
	time.Sleep(50 * time.Millisecond) // past the first check, waiting for the lock
	cancel()
	mu.Unlock()

	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := s.testUser(t); got.CurrentTripCode != "10" || got.CurrentTripBike != "E1" || got.RateMessageID != "101" {
		t.Errorf("user: %+v", got)
	}
}

func TestFailedSaveIsNotRetried(t *testing.T) {
	s := testServer(t, ratedUser())
	c := s.testTap(t, 101, "")
	s.db.Exec(`CREATE TRIGGER fail BEFORE UPDATE ON users BEGIN SELECT RAISE(ABORT, 'full'); END`)
	err := c.withRiderLock(func() error { c.user.CurrentTripCode = "A"; return nil })
	if err == nil {
		t.Fatal("no error")
	}
	s.db.Exec(`DROP TRIGGER fail`)

	s.db.Model(&User{ID: 1}).Update("current_trip_code", "B")
	if err := c.save(); err != nil {
		t.Fatal(err)
	}
	if got := s.testUser(t).CurrentTripCode; got != "B" {
		t.Errorf("trip code = %q", got)
	}
}

func TestPanicSavesUnderLock(t *testing.T) {
	s := testServer(t, ratedUser())
	c := s.testTap(t, 101, "")
	func() {
		defer func() { _ = recover() }()
		_ = c.withRiderLock(func() error { c.user.CurrentTripCode = "A"; panic("x") })
	}()
	if got := s.testUser(t).CurrentTripCode; got != "A" {
		t.Errorf("trip code = %q", got)
	}
	if !s.riderLock(1).TryLock() {
		t.Error("the lock is still held")
	}
}
