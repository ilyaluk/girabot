package main

import (
	"crypto/ed25519"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	tele "gopkg.in/telebot.v3"

	"github.com/ilyaluk/girabot/internal/gira"
)

//go:embed webapp/index.html
var indexHTML []byte

var staticServer = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html")
	// an old page may not understand what the API returns
	w.Header().Set("Cache-Control", "no-cache")
	w.Write(indexHTML)
})

func (s *server) handleWebStations(w http.ResponseWriter, r *http.Request) {
	uid, err := s.validateTgUserId(r)
	if err != nil {
		log.Printf("web validateTgUserId: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	var user User
	s.db.First(&user, uid)

	girac := gira.New(&http.Client{}, s.getSessionSource(uid))

	stations, err := girac.GetStations(r.Context())
	if err != nil {
		log.Printf("web GetStations: %v", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(newMapData(user, stations))
}

// mapData is what the map page shows.
type mapData struct {
	// OnTrip makes the map open with free docks instead of bikes.
	OnTrip   bool         `json:"on_trip"`
	Stations []mapStation `json:"stations"`
}

type mapStation struct {
	Number    string  `json:"number"`
	Name      string  `json:"name"`
	Lat       float64 `json:"lat"`
	Lng       float64 `json:"lng"`
	Bikes     int     `json:"bikes"`
	Docks     int     `json:"docks"`
	FreeDocks int     `json:"free_docks"`
	Status    string  `json:"status"`
	FavName   string  `json:"fav_name,omitempty"`
}

func newMapData(user User, stations []gira.Station) mapData {
	res := mapData{
		// A finished trip stays saved until it is rated.
		OnTrip:   user.CurrentTripCode != "" && !user.CurrentTripRateAwaiting,
		Stations: make([]mapStation, len(stations)),
	}
	for i, station := range stations {
		status := "active"
		if station.Status != gira.AssetStatusActive {
			status = "inactive"
		}

		res.Stations[i] = mapStation{
			Number:    station.Number(),
			Name:      station.Location(),
			Lat:       station.Latitude,
			Lng:       station.Longitude,
			Bikes:     station.Bikes,
			Docks:     station.Docks,
			FreeDocks: max(0, station.FreeDocks),
			Status:    status,
			FavName:   user.Favorites[station.Serial],
		}
	}
	return res
}

func (s *server) handleWebSelectStation(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	stationNum := q.Get("number")

	if _, err := strconv.ParseUint(stationNum, 10, 16); err != nil || len(stationNum) > 4 {
		log.Printf("web select station: bad station number: %q", stationNum)
		http.Error(w, "bad station number", http.StatusBadRequest)
		return
	}

	// we need to drop the number from the query, so that tg hash validation grabs only tg-specific params
	q.Del("number")
	r.URL.RawQuery = q.Encode()

	_, err := s.validateTgUserId(r)
	if err != nil {
		log.Printf("web validateTgUserId: %v", err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Apparently, correct serialization is implemented only on Results type, not on Result
	results := tele.Results{
		&tele.VenueResult{
			ResultBase: tele.ResultBase{
				// Why Venue? Because telegram api is weird, to say the least
				Type: "venue",
				// > Alternatively, you can use input_message_content to send a message with the
				// > specified content instead of the venue.
				// Jesus Christ, telegram api is a mess
				Content: &tele.InputTextMessageContent{
					Text: stationNum,
				},
			},
			// Nope, if we remove title, the query is not answered and for some reason parses as article
			Title: "f",
		},
	}

	resultsBytes, err := json.Marshal(results)
	if err != nil {
		log.Println("error marshalling results:", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	params := map[string]interface{}{
		"web_app_query_id": q.Get("query_id"),
		"result":           json.RawMessage(resultsBytes[1 : len(resultsBytes)-1]), // :harold:
	}

	_, err = s.bot.Raw("answerWebAppQuery", params)
	if err != nil {
		log.Println("error answering webapp query:", err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
}

// telegramPublicKey is the key Telegram signs Mini App data with in its
// production environment.
var telegramPublicKey = mustDecodeHex("e7bf03a2fa4602af4580703d88dda5bb59f32ed8b02a56c187fe7d34caed242d")

func mustDecodeHex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func (s *server) validateTgUserId(r *http.Request) (int64, error) {
	return validateInitData(r.URL.Query(), s.bot.Me.ID, telegramPublicKey, time.Now())
}

// validateInitData checks that Telegram signed the Mini App data for this bot,
// and returns the ID of the user it was issued to. Unlike the hash, the
// signature can be checked without the bot token.
// https://core.telegram.org/bots/webapps#validating-data-for-third-party-use
func validateInitData(q url.Values, botID int64, key ed25519.PublicKey, now time.Time) (int64, error) {
	signature, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(q.Get("signature"), "="))
	if err != nil {
		return 0, fmt.Errorf("bad signature format")
	}

	// Data-check-string is "<bot_id>:WebAppData" followed by all received fields
	// except hash and signature, sorted alphabetically, in the format key=<value>.
	// A line feed character ('\n', 0x0A) is used as separator.
	keys := make([]string, 0, len(q))
	for k := range q {
		if k != "hash" && k != "signature" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)

	dataCheckParts := []string{fmt.Sprintf("%d:WebAppData", botID)}
	for _, k := range keys {
		dataCheckParts = append(dataCheckParts, fmt.Sprintf("%s=%s", k, q.Get(k)))
	}

	if !ed25519.Verify(key, []byte(strings.Join(dataCheckParts, "\n")), signature) {
		return 0, fmt.Errorf("bad signature")
	}

	authDate, err := strconv.ParseInt(q.Get("auth_date"), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("bad auth_date")
	}

	delta := now.Sub(time.Unix(authDate, 0))
	if math.Abs(delta.Minutes()) > 10 {
		return 0, fmt.Errorf("bad auth_date")
	}

	var tgUser struct {
		ID int64
	}

	if err := json.Unmarshal([]byte(q.Get("user")), &tgUser); err != nil {
		return 0, fmt.Errorf("bad user")
	}

	return tgUser.ID, nil
}
