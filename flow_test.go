package main

import (
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"

	"github.com/ilyaluk/girabot/internal/gira"
)

// useTelegram makes the bot's calls go through answer, which may return an error
// description. The methods called are added to the returned list.
func (s *server) useTelegram(t *testing.T, answer func(method, body string) string) *[]string {
	t.Helper()
	var calls []string
	bot, err := tele.NewBot(tele.Settings{Offline: true, Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		sent, _ := io.ReadAll(r.Body)
		method := path.Base(r.URL.Path)
		calls = append(calls, method)
		body := `{"ok":true,"result":{"message_id":300,"chat":{"id":1}}}`
		if e := answer(method, string(sent)); e != "" {
			body = `{"ok":false,"error_code":400,"description":"` + e + `"}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}})
	if err != nil {
		t.Fatal(err)
	}
	bot.Me = &tele.User{ID: 77}
	s.bot = bot
	return &calls
}

func TestPrivateOnly(t *testing.T) {
	s := testServer(t, ratedUser())
	for chat, want := range map[tele.ChatType]bool{tele.ChatPrivate: true, tele.ChatGroup: false, tele.ChatSuperGroup: false, tele.ChatChannel: false} {
		called := false
		c := s.bot.NewContext(tele.Update{Message: &tele.Message{Text: "/status", Sender: &tele.User{ID: 1}, Chat: &tele.Chat{ID: 1, Type: chat}}})
		if err := privateOnly(func(tele.Context) error { called = true; return nil })(c); err != nil || called != want {
			t.Errorf("%s: called %v, %v", chat, called, err)
		}
	}
}

func TestActiveTripMessage(t *testing.T) {
	trip := gira.TripUpdate{Code: "10", Bike: "E1", StartDate: time.Now()}
	for _, tt := range []struct {
		name, id, editErr string
		wantCalls         []string
		wantID            string
	}{
		{"edited", "150", "", []string{"editMessageText"}, "150"},
		{"deleted by the rider", "150", "Bad Request: message to edit not found", []string{"editMessageText", "sendMessage"}, "300"},
		{"other failure", "150", "Bad Gateway", []string{"editMessageText"}, "150"},
		{"lost", "", "", []string{"sendMessage"}, "300"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			u := ratedUser()
			u.CurrentTripMessageID = tt.id
			s := testServer(t, u)
			calls := s.useTelegram(t, func(method, _ string) string {
				if method == "editMessageText" {
					return tt.editErr
				}
				return ""
			})
			if err := s.testTap(t, 150, "").updateActiveTripMessage(trip); err != nil {
				t.Errorf("the watch would stop: %v", err)
			}
			if got := s.testUser(t).CurrentTripMessageID; got != tt.wantID || !slices.Equal(*calls, tt.wantCalls) {
				t.Errorf("message %q, calls %v", got, *calls)
			}
		})
	}
}

func TestFinishAfterFailedSend(t *testing.T) {
	u := ratedUser()
	u.RateMessageID, u.CurrentTripRateAwaiting, u.CurrentTripMessageID = "", false, "150"
	s := testServer(t, u)
	n := 0
	calls := s.useTelegram(t, func(string, string) string {
		if n++; n == 1 {
			return "Bad Gateway"
		}
		return ""
	})
	ch := make(chan gira.TripUpdate)
	close(ch)
	if err := s.testTap(t, 150, "").finishTrip(gira.TripUpdate{Code: "10", Finished: true, DetailsPending: true}, ch); err != nil {
		t.Fatal(err)
	}
	if want := []string{"sendMessage", "deleteMessage", "sendMessage", "sendMessage"}; !slices.Equal(*calls, want) {
		t.Errorf("calls = %v", *calls)
	}
	if got := s.testUser(t); got.FinishedTrips != 1 || got.RateMessageID != "300" {
		t.Errorf("user: %+v", got)
	}
}

// The rider opened the rating with /rate before the watch saw the end.
func TestFinishKeepsOpenRating(t *testing.T) {
	s := testServer(t, ratedUser())
	ch := make(chan gira.TripUpdate)
	close(ch)
	if err := s.testTap(t, 150, "").finishTrip(gira.TripUpdate{Code: "10", Finished: true}, ch); err != nil {
		t.Fatal(err)
	}
	if got := s.testUser(t); got.RateMessageID != "101" || got.CurrentTripRating.Rating != 2 || got.FinishedTrips != 1 {
		t.Errorf("user: %+v", got)
	}
}

func TestRateAgainKeepsDraft(t *testing.T) {
	for _, fail := range []string{"", "Bad Gateway"} {
		s := testServer(t, ratedUser())
		s.useTelegram(t, func(method, _ string) string {
			if method == "sendMessage" {
				return fail
			}
			return ""
		})
		err := s.testTap(t, 1, "").handleSendRateMsg()
		want := "300"
		if fail != "" {
			want = "101"
		}
		if (err != nil) != (fail != "") {
			t.Errorf("err = %v", err)
		}
		if got := s.testUser(t); got.RateMessageID != want || got.CurrentTripRating.Rating != 2 || !got.CurrentTripRateAwaiting {
			t.Errorf("fail %q: %+v", fail, got)
		}
	}
}

func TestFailedCommentPrompt(t *testing.T) {
	s := testServer(t, ratedUser())
	s.useTelegram(t, func(method, _ string) string {
		if method == "editMessageText" {
			return "Bad Gateway"
		}
		return ""
	})
	if err := ratingHandler((*customContext).handleRateAddText)(s.testTap(t, 101, "")); err == nil {
		t.Error("no error")
	}
	if got := s.testUser(t).State; got != UserStateLoggedIn {
		t.Errorf("state = %v", got)
	}
}

func textContext(t *testing.T, s *server, msg *tele.Message) *customContext {
	t.Helper()
	msg.Sender, msg.Chat = &tele.User{ID: 1}, &tele.Chat{ID: 1, Type: tele.ChatPrivate}
	u := s.testUser(t)
	c, cancel := s.newCustomContext(s.bot.NewContext(tele.Update{Message: msg}), &u)
	t.Cleanup(cancel)
	return c
}

func TestCommentForOlderPrompt(t *testing.T) {
	u := ratedUser()
	u.State = UserStateWaitingForRateComment
	s := testServer(t, u)
	c := textContext(t, s, &tele.Message{ID: 5, Text: "for the last trip"})
	s.db.Model(&User{ID: 1}).Updates(map[string]any{"current_trip_code": "11", "rate_message_id": "102"})
	if err := c.handleText(); err != nil {
		t.Fatal(err)
	}
	if got := s.testUser(t).CurrentTripRating.Comment; got != "" {
		t.Errorf("comment %q went to the next trip", got)
	}
}

func TestMapSelectionIsNotAComment(t *testing.T) {
	u := ratedUser()
	u.State = UserStateWaitingForRateComment
	s := testServer(t, u)
	s.useTelegram(t, func(string, string) string { return "" })
	// not a real station number, so that nothing is looked up
	if err := textContext(t, s, &tele.Message{ID: 5, Text: "x", Via: &tele.User{ID: 77}}).handleText(); err != nil {
		t.Fatal(err)
	}
	if got := s.testUser(t); got.CurrentTripRating.Comment != "" || got.State != UserStateWaitingForRateComment {
		t.Errorf("user: %+v", got)
	}
}

func TestEscapeMarkdown(t *testing.T) {
	if got := escapeMarkdown("[_a*`"); got != "\\[\\_a\\*\\`" {
		t.Errorf("got %s", got)
	}
}
