package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"

	"github.com/ilyaluk/girabot/internal/gira"
)

// Data signed by Telegram itself, a public sample from
// https://github.com/Telegram-Mini-Apps/init-data-golang
const (
	sampleInitData = "user=%7B%22id%22%3A279058397%2C%22first_name%22%3A%22Vladislav%20%2B%20-%20%3F%20%5C%2F%22%2C%22last_name%22%3A%22Kibenko%22%2C%22username%22%3A%22vdkfrost%22%2C%22language_code%22%3A%22ru%22%2C%22is_premium%22%3Atrue%2C%22allows_write_to_pm%22%3Atrue%2C%22photo_url%22%3A%22https%3A%5C%2F%5C%2Ft.me%5C%2Fi%5C%2Fuserpic%5C%2F320%5C%2F4FPEE4tmP3ATHa57u6MqTDih13LTOiMoKoLDRG4PnSA.svg%22%7D&chat_instance=8134722200314281151&chat_type=private&auth_date=1733584787&hash=2174df5b000556d044f3f020384e879c8efcab55ddea2ced4eb752e93e7080d6&signature=zL-ucjNyREiHDE8aihFwpfR9aggP2xiAo3NSpfe-p7IbCisNlDKlo7Kb6G4D0Ao2mBrSgEk4maLSdv6MLIlADQ"
	sampleBotID    = 7342037359
	sampleUserID   = 279058397
)

var sampleAuthDate = time.Unix(1733584787, 0)

func TestValidateInitData(t *testing.T) {
	tests := []struct {
		name    string
		botID   int64
		now     time.Time
		change  func(q url.Values)
		wantErr string
	}{
		{name: "ok"},
		{name: "ok with padding", change: func(q url.Values) { q.Set("signature", q.Get("signature")+"==") }},
		{name: "hash is not used", change: func(q url.Values) { q.Del("hash") }},
		{name: "ok near the limit", now: sampleAuthDate.Add(9 * time.Minute)},
		{name: "expired", now: sampleAuthDate.Add(11 * time.Minute), wantErr: "bad auth_date"},
		{name: "from the future", now: sampleAuthDate.Add(-11 * time.Minute), wantErr: "bad auth_date"},
		{name: "another bot", botID: sampleBotID + 1, wantErr: "bad signature"},
		{name: "another user", change: func(q url.Values) { q.Set("user", `{"id":1}`) }, wantErr: "bad signature"},
		{name: "extra field", change: func(q url.Values) { q.Set("number", "101") }, wantErr: "bad signature"},
		{name: "newer auth_date", change: func(q url.Values) { q.Set("auth_date", "1733584788") }, wantErr: "bad signature"},
		{name: "no signature", change: func(q url.Values) { q.Del("signature") }, wantErr: "bad signature"},
		{name: "bad base64", change: func(q url.Values) { q.Set("signature", "!!!") }, wantErr: "bad signature format"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			q, err := url.ParseQuery(sampleInitData)
			if err != nil {
				t.Fatal(err)
			}
			if tt.change != nil {
				tt.change(q)
			}
			if tt.botID == 0 {
				tt.botID = sampleBotID
			}
			if tt.now.IsZero() {
				tt.now = sampleAuthDate
			}

			uid, err := validateInitData(q, tt.botID, telegramPublicKey, tt.now)
			if tt.wantErr != "" {
				if err == nil || err.Error() != tt.wantErr || uid != 0 {
					t.Fatalf("got user %d, error %v, want error %q", uid, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if uid != sampleUserID {
				t.Errorf("got user %d", uid)
			}
		})
	}
}

// Selecting a station adds the station number to the signed fields, which has to
// be taken out again before checking the signature.
func TestSelectStationSignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func(old []byte) { telegramPublicKey = old }(telegramPublicKey)
	telegramPublicKey = pub

	// The data is long expired: failing on that proves the signature passed, and
	// stops the handler before it calls Telegram.
	const signed = "42:WebAppData\nauth_date=1\nquery_id=q\nuser={}"
	q := url.Values{
		"auth_date": {"1"}, "query_id": {"q"}, "user": {"{}"}, "hash": {"00"}, "number": {"101"},
		"signature": {base64.RawURLEncoding.EncodeToString(ed25519.Sign(priv, []byte(signed)))},
	}

	s := &server{bot: &tele.Bot{Me: &tele.User{ID: 42}}}
	w := httptest.NewRecorder()
	s.handleWebSelectStation(w, httptest.NewRequest("GET", "/api/selectStation?"+q.Encode(), nil))

	if got := strings.TrimSpace(w.Body.String()); got != "bad auth_date" {
		t.Errorf("got %q, want the request to pass the signature check and fail on auth_date", got)
	}
}

func TestMapData(t *testing.T) {
	stations := []gira.Station{
		{Serial: "1", Name: "427 - Av. República", Status: gira.AssetStatusActive, Bikes: 3, Docks: 12, FreeDocks: 8},
		{Serial: "2", Name: "105 - Centro", FreeDocks: -1},
	}
	got := newMapData(User{Favorites: map[gira.StationSerial]string{"1": "Work"}}, stations)
	want := []mapStation{
		{Number: "427", Name: "Av. República", Bikes: 3, Docks: 12, FreeDocks: 8, Status: "active", FavName: "Work"},
		{Number: "105", Name: "Centro", Status: "inactive"},
	}
	if !reflect.DeepEqual(got.Stations, want) {
		t.Errorf("stations = %+v", got.Stations)
	}

	for name, tt := range map[string]struct {
		user User
		want bool
	}{
		"no trip":         {User{}, false},
		"on a trip":       {User{CurrentTripCode: "1"}, true},
		"awaiting rating": {User{CurrentTripCode: "1", CurrentTripRateAwaiting: true}, false},
	} {
		if got := newMapData(tt.user, nil).OnTrip; got != tt.want {
			t.Errorf("%s: on trip = %v", name, got)
		}
	}
}
