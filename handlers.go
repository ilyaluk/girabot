package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net/mail"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	tele "gopkg.in/telebot.v3"
	"gopkg.in/telebot.v3/middleware"

	"github.com/ilyaluk/girabot/internal/gira"
	"github.com/ilyaluk/girabot/internal/vaimoo"
)

func setupHandlers(s *server) {
	s.bot.Use(middleware.Recover())
	s.bot.Use(s.checkUpdateIDMiddleware)
	s.bot.Use(privateOnly)
	s.bot.Use(s.addCustomContext)

	s.bot.Handle("/start", wrapHandler((*customContext).handleStart))
	s.bot.Handle("/login", wrapHandler((*customContext).handleLogin))
	s.bot.Handle(cmdLoginLink, wrapHandler((*customContext).handleLoginLink))
	s.bot.Handle(tele.OnText, wrapHandler((*customContext).handleText))

	s.bot.Handle("/debug", wrapHandler((*customContext).handleDebug), allowlist(*adminID))
	s.bot.Handle("\f"+btnKeyTypeRetryDebug, wrapHandler((*customContext).handleDebugRetry), allowlist(*adminID))

	authed := s.bot.Group()
	authed.Use(s.checkLoggedIn)

	authed.Handle("/help", wrapHandler((*customContext).handleHelp))
	authed.Handle("/status", wrapHandler((*customContext).handleStatus))
	authed.Handle(tele.OnLocation, wrapHandler((*customContext).handleLocation))
	authed.Handle("/rate", wrapHandler((*customContext).handleSendRateMsg))

	authed.Handle("/test", wrapHandler((*customContext).handleLocationTest), allowlist(*adminID))

	authed.Handle(&btnFavorites, wrapHandler((*customContext).handleShowFavorites))
	authed.Handle(&btnStatus, wrapHandler((*customContext).handleStatus))
	authed.Handle(&btnHelp, wrapHandler((*customContext).handleHelp))

	authed.Handle(&btnLegacyMap, wrapHandler((*customContext).handleShowMapLegacy))
	authed.Handle(&btnLegacyCancelMenu, wrapHandler((*customContext).handleShowMapLegacy))
	authed.Handle(&btnLegacyFeedback, wrapHandler((*customContext).handleFeedback))

	authed.Handle("\f"+btnKeyTypeStation, wrapHandler((*customContext).handleStation))
	authed.Handle("\f"+btnKeyTypeBike, wrapHandler((*customContext).handleTapBike))
	authed.Handle("\f"+btnKeyTypeBikeUnlock, wrapHandler((*customContext).handleUnlockBike))
	authed.Handle("\f"+btnKeyTypeCloseMenu, wrapHandler((*customContext).deleteCallbackMessageWithReply))
	authed.Handle("\f"+btnKeyTypeCloseMenuKeepReply, wrapHandler((*customContext).deleteCallbackMessage))
	authed.Handle("\f"+btnKeyTypeIgnore, wrapHandler((*customContext).respond))

	authed.Handle("\f"+btnKeyTypeAddFav, wrapHandler((*customContext).handleAddFavorite))
	authed.Handle("\f"+btnKeyTypeRemoveFav, wrapHandler((*customContext).handleRemoveFavorite))
	authed.Handle("\f"+btnKeyTypeRenameFav, wrapHandler((*customContext).handleRenameFavorite))

	authed.Handle("\f"+btnKeyTypeRateStar, ratingHandler((*customContext).handleRateStar))
	authed.Handle("\f"+btnKeyTypeRateReason, ratingHandler((*customContext).handleRateReason))
	authed.Handle("\f"+btnKeyTypeRateAddText, ratingHandler((*customContext).handleRateAddText))
	authed.Handle("\f"+btnKeyTypeRateCommentCancel, ratingHandler((*customContext).handleCancelAddComment))
	authed.Handle("\f"+btnKeyTypeRateSubmit, ratingHandler((*customContext).handleRateSubmit))
}

// wrapHandler wraps handler that accepts custom context to handler that accepts telebot context.
func wrapHandler(f func(cc *customContext) error) func(tele.Context) error {
	return func(c tele.Context) error {
		return f(c.(*customContext))
	}
}

const (
	btnKeyTypeStation    = "station"
	btnKeyTypeBike       = "bike"
	btnKeyTypeBikeUnlock = "unlock_bike"

	btnKeyTypeCloseMenu          = "close_menu"
	btnKeyTypeCloseMenuKeepReply = "close_menu_keep_reply"

	btnKeyTypeAddFav    = "add_favorite"
	btnKeyTypeRenameFav = "rename_favorite"
	btnKeyTypeRemoveFav = "remove_favorite"

	btnKeyTypeRateStar          = "rate_star"
	btnKeyTypeRateReason        = "rate_reason"
	btnKeyTypeRateAddText       = "rate_add_text"
	btnKeyTypeRateCommentCancel = "rate_comment_cancel"
	btnKeyTypeRateSubmit        = "rate_submit"

	btnKeyTypeRetryDebug = "retry_debug"

	btnKeyTypeIgnore = "ignore"

	// cmdLoginLink is also matched in getAction to keep credentials out of logs
	cmdLoginLink = "/loginlink"
)

var (
	menu = &tele.ReplyMarkup{ResizeKeyboard: true}

	btnLocation  = menu.Location("📍 Location")
	btnFavorites = menu.Text("⭐️ Favorites")
	btnStatus    = menu.Text("ℹ️ Status")
	btnHelp      = menu.Text("❓ Help")

	btnLegacyMap        = menu.Text("🗺️ Map")
	btnLegacyFeedback   = menu.Text("📝 Feedback")
	btnLegacyCancelMenu = menu.Text("❌ Cancel")
)

func init() {
	menu.Reply(
		menu.Row(btnLocation, btnFavorites),
		menu.Row(btnStatus, btnHelp, btnLegacyFeedback),
	)
}

func (c *customContext) handleStart() error {
	// a deep link can carry credentials, see parseLoginPayload for the format
	email, pwd, err := parseLoginPayload(c.Message().Payload)
	if err == nil {
		return c.handleDeepLinkLogin(email, pwd)
	}

	badLink := !errors.Is(err, errNotLoginPayload)
	if badLink {
		log.Println("bot: bad login deep link:", err)
		// The payload might still hold a password.
		c.tryDeleteCredentials()
	}

	if err := c.Send(messageHello, tele.ModeMarkdown); err != nil {
		return err
	}

	if badLink {
		if err := c.Send("⚠️ The login link you used is malformed, let's log in the manual way."); err != nil {
			return err
		}
	}

	return c.handleLogin()
}

const (
	// loginPayloadPrefix marks a payload that carries credentials. Single
	// character, as base64 of "email:password" eats the budget below fast.
	loginPayloadPrefix = "L"
	// maxStartPayloadLen is the deep link payload limit Telegram documents
	maxStartPayloadLen = 64
)

var errNotLoginPayload = errors.New("payload is not a login one")

// makeLoginPayload encodes credentials into a deep link payload.
func makeLoginPayload(email, password string) (string, error) {
	payload := loginPayloadPrefix + base64.RawURLEncoding.EncodeToString([]byte(email+":"+password))
	if len(payload) > maxStartPayloadLen {
		return "", fmt.Errorf("payload of %d characters does not fit into a deep link", len(payload))
	}
	return payload, nil
}

// maxLoginLinkCredsLen is the longest "email:password" that fits into a deep
// link payload.
var maxLoginLinkCredsLen = func() int {
	n := 0
	for len(loginPayloadPrefix)+base64.RawURLEncoding.EncodedLen(n+1) <= maxStartPayloadLen {
		n++
	}
	return n
}()

// parseLoginPayload decodes credentials out of a payload of the form
// "L<base64url(email:password)>". Telegram only passes A-Z, a-z, 0-9, '_' and
// '-' through a deep link, hence base64url.
func parseLoginPayload(payload string) (email, password string, err error) {
	enc, ok := strings.CutPrefix(payload, loginPayloadPrefix)
	if !ok {
		return "", "", errNotLoginPayload
	}

	// Padding is not allowed in a payload, but be lenient to link generators.
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(enc, "="))
	if err != nil {
		return "", "", fmt.Errorf("decoding payload: %w", err)
	}

	email, password, ok = strings.Cut(string(raw), ":")
	if !ok {
		return "", "", errors.New("payload has no email/password separator")
	}
	if password == "" {
		return "", "", errors.New("payload has empty password")
	}

	if !validEmail(email) {
		return "", "", errors.New("payload has invalid email")
	}

	return email, password, nil
}

// validEmail reports whether s is a bare email address, e.g. not one with a
// display name around it.
func validEmail(s string) bool {
	parsed, err := mail.ParseAddress(s)
	return err == nil && parsed.Address == s
}

// splitCredentials splits an "email<whitespace>password" pair, the way one
// would paste both at once. ok is false if s doesn't look like such a pair.
func splitCredentials(s string) (email, password string, ok bool) {
	s = strings.TrimSpace(s)

	i := strings.IndexFunc(s, unicode.IsSpace)
	if i < 0 {
		return "", "", false
	}

	email, password = s[:i], strings.TrimSpace(s[i:])
	if password == "" || !validEmail(email) {
		return "", "", false
	}
	return email, password, true
}

// commandArgs returns everything after the command name of a message text.
// Message.Payload can't be used for that, as it stops at the first newline.
func commandArgs(text string) string {
	i := strings.IndexFunc(text, unicode.IsSpace)
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(text[i:])
}

// handleLoginLink replies with a deep link that logs whoever opens it in with
// the credentials given as command arguments.
func (c *customContext) handleLoginLink() error {
	email, pwd, ok := splitCredentials(commandArgs(c.Text()))
	if !ok {
		return c.Send(messageLoginLinkUsage, tele.ModeMarkdown)
	}

	c.tryDeleteCredentials()

	payload, err := makeLoginPayload(email, pwd)
	if err != nil {
		log.Println("bot: not making a login link:", err)
		return c.Send(fmt.Sprintf(
			"Email and password are too long for a Telegram deep link: "+
				"they have to fit into %d characters together, yours take %d. 😔",
			// the limit is on "email:password", so the separator is not the user's to spend
			maxLoginLinkCredsLen-1, len(email)+len(pwd),
		))
	}

	// A payload can't hold a plaintext email, so an extra query parameter
	// labels the link for a human: clients ignore the ones they don't know.
	// Not a #fragment, which the docs call ignored, but tdesktop chokes on.
	// No markdown: a payload may contain '_', which it would eat as italics.
	return c.Send(fmt.Sprintf(
		"🔗 Here's a login link for %s:\n\n"+
			"https://t.me/%s?start=%s&email=%s\n\n"+
			"Whoever opens it gets logged in as this account, so treat it like the password itself. "+
			"Delete this message once you've shared or saved the link.",
		email, c.Bot().Me.Username, payload, email,
	), tele.NoPreview)
}

// handleDeepLinkLogin logs the user in with credentials from a /start deep link.
func (c *customContext) handleDeepLinkLogin(email, password string) error {
	// Clients hide the payload (they show a bare "/start"), but it's still there.
	c.tryDeleteCredentials()

	// Someone re-logging in via a link does not need the intro again.
	if c.user.State < UserStateLoggedIn {
		if err := c.Send(messageHello, tele.ModeMarkdown); err != nil {
			return err
		}
	}

	return c.loginWithCredentials(email, password)
}

// loginWithCredentials logs the user in with credentials that arrived in one
// go, and falls back to the manual flow if Gira does not like them.
func (c *customContext) loginWithCredentials(email, password string) error {
	m, err := c.Bot().Send(c.Recipient(), "Logging in...")
	if err != nil {
		return err
	}

	session, err := c.s.auth.Login(c, email, password)
	if errors.Is(err, vaimoo.ErrInvalidEmail) || errors.Is(err, vaimoo.ErrInvalidCredentials) {
		if _, err := c.Bot().Edit(m, "Gira rejected these credentials, let's log in the manual way."); err != nil {
			return err
		}
		return c.handleLogin()
	}
	if err != nil {
		return err
	}

	return c.finishLogin(session, m)
}

func (c *customContext) handleLogin() error {
	if err := c.Send(messageLogin); err != nil {
		return err
	}

	c.user.State = UserStateWaitingForEmail
	return nil
}

// finishLogin stores a fresh session, marks the user as logged in and greets
// them. progress is a "logging in" message, removed once the status is sent.
func (c *customContext) finishLogin(session *vaimoo.Session, progress tele.Editable) error {
	// Only a login that skipped handleLogin, which resets the state, can find
	// the user logged in: a deep link swapping accounts. Spare them the help.
	relogin := c.user.State >= UserStateLoggedIn

	// the ID is dropped below, so this is the last chance to delete the message
	c.tryDeleteEmail()

	// The lock keeps a rating of the old account from being sent as the new one.
	// The login counts from here on, even if a message below fails.
	err := c.withRiderLock(func() error {
		switched, err := c.getSessionSource().login(session)
		if err != nil {
			return err
		}
		// The old session may be gone already, hence the saved account.
		if c.user.GiraUserID != 0 {
			switched = c.user.GiraUserID != session.UserID
		}
		c.user.GiraUserID = session.UserID
		c.user.Email = ""
		c.user.EmailMessageID = 0
		c.user.State = UserStateLoggedIn
		if switched {
			c.cancelTripWatch()
			c.dropTrip("You switched to another Gira account.")
		}
		return nil
	})
	if err != nil {
		return err
	}

	if err := c.handleStatus(); err != nil {
		return err
	}

	if err := c.Bot().Delete(progress); err != nil {
		return err
	}

	if relogin {
		return nil
	}
	return c.handleHelp()
}

// cancelTripWatch stops the rider's trip watch, if there is one.
func (c *customContext) cancelTripWatch() {
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	if cancel, ok := c.s.activeTripsCancels[c.user.ID]; ok {
		cancel()
	}
}

// dropTrip forgets a trip that belongs to another Gira account, and its rating.
// Runs under withRiderLock.
func (c *customContext) dropTrip(reason string) {
	if c.user.CurrentTripMessageID != "" {
		if _, err := c.Bot().Edit(c.getActiveTripMsg(), reason+" I no longer follow this trip.", &tele.ReplyMarkup{}); err != nil {
			log.Printf("[uid:%d] could not close the trip message: %v", c.user.ID, err)
		}
	}
	if c.user.RateMessageID != "" {
		if _, err := c.Bot().Edit(c.getRateMsg(), reason+" The trip was not rated.", &tele.ReplyMarkup{}); err != nil {
			log.Printf("[uid:%d] could not close the rating message: %v", c.user.ID, err)
		}
	}
	c.resetRating()
	c.user.CurrentTripCode = ""
	c.user.CurrentTripBike = ""
	c.user.CurrentTripMessageID = ""
}

func (c *customContext) handleText() error {
	// A station picked on the map arrives as a text sent via this bot. It is never
	// the comment or name the bot may be waiting for.
	if via := c.Message().Via; via != nil && via.ID == c.Bot().Me.ID && c.user.State >= UserStateLoggedIn {
		return c.handleLoggedInText()
	}

	switch c.user.State {
	case UserStateNone:
		return c.handleStart()
	case UserStateWaitingForEmail:
		// A user might send both credentials at once, e.g. as two lines.
		if email, pwd, ok := splitCredentials(c.Text()); ok {
			c.tryDeleteCredentials()
			return c.loginWithCredentials(email, pwd)
		}

		email := c.Text()
		if !validEmail(email) {
			if err := c.Send("This does not look like valid email, please try again."); err != nil {
				return err
			}
			return c.deleteMessage(c.Message().ID)
		}

		c.user.Email = email
		c.user.EmailMessageID = c.Message().ID

		if err := c.Send(messagePassword); err != nil {
			return err
		}
		c.user.State = UserStateWaitingForPassword
		return nil
	case UserStateWaitingForPassword:
		pwd := c.Text()
		m, err := c.Bot().Send(c.Recipient(), "Logging in...")
		if err != nil {
			return err
		}

		session, err := c.s.auth.Login(c, c.user.Email, pwd)
		if errors.Is(err, vaimoo.ErrInvalidEmail) {
			if _, err := c.Bot().Edit(m, "Invalid email, please start over."); err != nil {
				return err
			}

			c.tryDeleteEmail()
			c.tryDeleteCredentials()

			return c.handleLogin()
		}

		if errors.Is(err, vaimoo.ErrInvalidCredentials) {
			if _, err := c.Bot().Edit(m,
				"Invalid credentials, please try different password.\n"+
					"To change email, run /login.",
			); err != nil {
				return err
			}

			c.tryDeleteCredentials()
			return nil
		}
		if err != nil {
			return err
		}

		c.tryDeleteCredentials()

		return c.finishLogin(session, m)
	case UserStateLoggedIn:
		return c.handleLoggedInText()
	case UserStateWaitingForFavName:
		name := c.Text()
		if utf8.RuneCountInString(name) > 2 {
			return c.Send("Name too long, try again")
		}
		serial := c.user.EditingStationFav
		return c.withRiderLock(func() error {
			if c.user.State != UserStateWaitingForFavName || c.user.EditingStationFav != serial {
				return c.Send("Something else came up, please rename the station again.")
			}
			c.user.EditingStationFav = ""
			c.user.State = UserStateLoggedIn
			if _, ok := c.user.Favorites[serial]; !ok {
				return c.Send("This station is not in your favorites any more.")
			}
			c.user.Favorites[serial] = name
			return c.Send("Favorite renamed")
		})
	case UserStateWaitingForRateComment:
		promptID := c.user.RateMessageID
		return c.withRiderLock(func() error {
			if c.user.State != UserStateWaitingForRateComment || c.user.RateMessageID != promptID {
				return c.Send("This rating is closed, the comment was not saved.")
			}
			c.user.CurrentTripRating.Comment = c.Text()
			c.user.State = UserStateLoggedIn

			// delete message with rating comment
			if err := c.Delete(); err != nil {
				return err
			}

			if err := c.Send("Thanks for the comment! Don't forget to submit the rating."); err != nil {
				return err
			}

			_, err := c.Bot().Edit(
				c.getRateMsg(),
				messageRateTrip,
				getRateButtons(c.user.CurrentTripRating),
			)
			return err
		})
	default:
		return c.Send("Unknown state")
	}
}

// tryDeleteCredentials removes the current message, which holds credentials.
// A message too old or already gone is not worth failing a login over.
func (c *customContext) tryDeleteCredentials() {
	if err := c.Delete(); err != nil {
		log.Println("bot: error deleting message with credentials:", err)
	}
}

// tryDeleteEmail removes the remembered message with the user's email, if any.
func (c *customContext) tryDeleteEmail() {
	if c.user.EmailMessageID == 0 {
		return
	}
	if err := c.deleteMessage(c.user.EmailMessageID); err != nil {
		log.Println("bot: error deleting message with email:", err)
	}
}

func (c *customContext) deleteMessage(id int) error {
	return c.Bot().Delete(tele.StoredMessage{
		ChatID:    c.user.ID,
		MessageID: strconv.Itoa(id),
	})
}

func (s *server) checkLoggedIn(next tele.HandlerFunc) tele.HandlerFunc {
	return func(c tele.Context) error {
		cc := c.(*customContext)
		if cc.user.State < UserStateLoggedIn {
			return c.Send("Not logged in, use /login")
		}
		return next(c)
	}
}

func (c *customContext) handleHelp() error {
	return c.Send(messageHelp, tele.ModeMarkdown, menu)
}

func (c *customContext) handleFeedback() error {
	return c.Send(messageFeedback, tele.ModeMarkdown)
}

type UserState int

const (
	UserStateNone = UserState(iota)
	UserStateWaitingForEmail
	UserStateWaitingForPassword
	UserStateLoggedIn
	UserStateWaitingForFavName
	UserStateWaitingForRateComment
)

func (c *customContext) handleStatus() error {
	err, cleanup := c.sendTyping()
	if err != nil {
		return err
	}
	defer cleanup()

	info, err := c.gira.GetClientInfo(c)
	if err != nil {
		return err
	}

	info.ActiveSubscriptions = slices.DeleteFunc(info.ActiveSubscriptions, func(i gira.ClientSubscription) bool {
		return !i.Active
	})

	subscr := "‼️ You don't have any active subscriptions. Please purchase one in official app."
	if len(info.ActiveSubscriptions) > 0 {
		subscr = "Active subscriptions:\n"
		for _, s := range info.ActiveSubscriptions {
			subscr += fmt.Sprintf(
				"• %s (until %s)\n",
				escapeMarkdown(s.Name),
				s.ExpirationDate.Format("2006-01-02"),
			)
		}
	}

	var balanceWarning string
	if info.Balance < 0 {
		balanceWarning = " ⚠️ _You won't be able to unlock bikes until you top up in official app._"
	}

	return c.Send(fmt.Sprintf(
		"Logged in. Gira account info:\n"+
			"Name: `%s`\n"+
			"Balance: `%.2f€`%s\n"+
			"%s",
		info.Name,
		info.Balance,
		balanceWarning,
		subscr,
	), tele.ModeMarkdown)
}

func (c *customContext) handleLocationTest() error {
	return c.sendNearbyStations(&tele.Location{
		Lat: 38.725177,
		Lng: -9.149718,
	})
}

func (c *customContext) handleLocation() error {
	return c.sendNearbyStations(c.Message().Location)
}

const stationMaxResults = 5

func (c *customContext) sendNearbyStations(loc *tele.Location) error {
	err, cleanup := c.sendStationLoader()
	if err != nil {
		return err
	}
	defer cleanup()

	ss, err := c.gira.GetStations(c)
	if err != nil {
		return err
	}

	ss = slices.DeleteFunc(ss, func(i gira.Station) bool {
		return i.Status != gira.AssetStatusActive
	})

	slices.SortFunc(ss, func(i, j gira.Station) int {
		return cmp.Compare(distance(i, loc), distance(j, loc))
	})

	return c.sendStationList(ss[:min(stationMaxResults, len(ss))], loc)
}

func (c *customContext) sendStationLoader() (error, func()) {
	m, err := c.Bot().Send(c.Recipient(), "Loading stations...")
	if err != nil {
		return err, nil
	}
	err, cleanup := c.sendTyping()
	if err != nil {
		return err, nil
	}
	return nil, func() {
		cleanup()
		if err := c.Bot().Delete(m); err != nil {
			log.Println("error deleting message:", err)
		}
	}
}

func (c *customContext) sendTyping() (error, func()) {
	if err := c.Notify(tele.Typing); err != nil {
		return err, nil
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-time.After(4 * time.Second):
				if err := c.Notify(tele.Typing); err != nil {
					log.Println("error notifying typing:", err)
					return
				}
			case <-done:
				return
			}
		}
	}()
	return nil, func() {
		close(done)
	}
}

// escapeMarkdown escapes what Telegram's legacy Markdown gives a meaning to.
func escapeMarkdown(s string) string {
	return strings.NewReplacer("_", "\\_", "*", "\\*", "`", "\\`", "[", "\\[").Replace(s)
}

// sendStationList sends a list of stations to the user.
// If loc is not nil, it will also show the distance to the station.
// Callers should not pass more than 5 stations at once.
func (c *customContext) sendStationList(stations []gira.Station, loc *tele.Location) error {
	stationsBikes := make([]gira.Bikes, len(stations))
	wg := sync.WaitGroup{}
	wg.Add(len(stations))
	for i, s := range stations {
		go func(i int, s gira.StationSerial) {
			defer wg.Done()
			bikes, err := c.gira.GetStationBikes(c, s)
			if err != nil {
				return
			}
			stationsBikes[i] = bikes
		}(i, s.Serial)
	}
	wg.Wait()

	sb := strings.Builder{}
	rm := &tele.ReplyMarkup{}

	for i, s := range stations {
		var dist string
		if loc != nil {
			dist = fmt.Sprintf(" (_%.0fm_)", distance(s, loc))
		}

		var fav string
		if name := c.user.Favorites[s.Serial]; name != "" {
			fav = fmt.Sprintf("[%s] ", name)
		}

		sb.WriteString(fmt.Sprintf(
			"• %s*%s*%s: %s\n",
			escapeMarkdown(fav),
			s.Number(),
			dist,
			s.Location(),
		))

		btnText := fmt.Sprintf(
			"%s%s: %2d ⚡️ %2d 🆓",
			fav,
			s.Number(),
			len(stationsBikes[i]),
			s.FreeDocks,
		)

		rm.InlineKeyboard = append(rm.InlineKeyboard, []tele.InlineButton{
			{
				Unique: btnKeyTypeStation,
				Text:   btnText,
				Data:   string(s.Serial),
			},
		})
	}

	rm.InlineKeyboard = append(rm.InlineKeyboard, []tele.InlineButton{{
		Unique: btnKeyTypeCloseMenu,
		Text:   "Close",
	}})

	return c.Reply(sb.String(), tele.NoPreview, tele.ModeMarkdown, rm)
}

// distance returns the distance in meters between the station and the location.
//
//goland:noinspection ALL
func distance(station gira.Station, location *tele.Location) float64 {
	// https://www.movable-type.co.uk/scripts/latlong.html
	lat1 := station.Latitude
	lon1 := station.Longitude
	lat2 := float64(location.Lat)
	lon2 := float64(location.Lng)

	const r = 6371e3           // metres
	φ1 := lat1 * math.Pi / 180 // φ, λ in radians
	φ2 := lat2 * math.Pi / 180
	Δφ := (lat2 - lat1) * math.Pi / 180
	Δλ := (lon2 - lon1) * math.Pi / 180

	a := math.Sin(Δφ/2)*math.Sin(Δφ/2) +
		math.Cos(φ1)*math.Cos(φ2)*
			math.Sin(Δλ/2)*math.Sin(Δλ/2)
	c := 2 * math.Atan2(math.Sqrt(a), math.Sqrt(1-a))

	return r * c
}

func (c *customContext) handleLoggedInText() error {
	txt := c.Text()

	// if got number, first try to treat it as station number:
	if _, err := strconv.Atoi(txt); err == nil {
		stations, err := c.gira.GetStations(c)
		if err != nil {
			return err
		}

		var station gira.Station
		for _, s := range stations {
			if s.Number() == txt {
				station = s
				break
			}
		}

		if station.Status == "" {
			return c.Send("Station not found")
		}

		if station.Status != gira.AssetStatusActive {
			return c.Send("Sorry, station is not active")
		}

		return c.handleStationInner(station.Serial)
	}

	// a bike plate, e.g. E2032, names a bike directly
	if chr := strings.ToLower(txt[:1])[0]; chr == 'e' {
		if _, err := strconv.Atoi(txt[1:]); err == nil {
			return c.handleBikeName(txt)
		}
	}

	return c.Send("Unknown command, try /help")
}

// handleBikeName sends the unlock message for a bike named by its plate.
func (c *customContext) handleBikeName(name string) error {
	err, cleanup := c.sendTyping()
	if err != nil {
		return err
	}
	defer cleanup()

	bike, err := c.gira.GetBike(c, name)
	if errors.Is(err, gira.ErrNoBikeFound) {
		return c.Send("Bike not found")
	}
	if err != nil {
		return err
	}

	return c.sendBikeMessage(bike.CallbackData())
}

func (c *customContext) handleStation() error {
	cb := c.Callback()
	if cb == nil {
		return c.Send("No callback")
	}

	serialStr, cb2, _ := strings.Cut(cb.Data, "|")
	serial := gira.StationSerial(serialStr)

	if cb2 == "delete_msg" {
		station, err := c.gira.GetStation(c, serial)
		if err != nil {
			return err
		}

		if station.Status != gira.AssetStatusActive {
			if err := c.Send("Sorry, station is not active anymore"); err != nil {
				return err
			}

			return c.deleteCallbackMessage()
		}
	}

	if err := c.handleStationInner(serial); err != nil {
		return err
	}

	if cb2 == "delete_msg" {
		return c.deleteCallbackMessage()
	}

	return nil
}

func (c *customContext) handleStationInner(serial gira.StationSerial) error {
	err, cleanup := c.sendTyping()
	if err != nil {
		return err
	}
	defer cleanup()

	// Read fresh: the rider is about to act on this keyboard.
	station, err := c.gira.GetStation(c, serial)
	if err != nil {
		return err
	}

	bikes, err := c.gira.GetStationBikes(c, serial)
	if err != nil {
		return err
	}

	// the newest bikes have the highest plate numbers, so mark the top one
	var maxBike gira.Bike
	for _, bike := range bikes {
		if bike.Number() > maxBike.Number() {
			maxBike = bike
		}
	}

	var dockBtns []tele.Btn
	for _, bike := range bikes {
		dockBtns = append(dockBtns, tele.Btn{
			Unique: btnKeyTypeBike,
			Text:   bike.ButtonString(bike.Name == maxBike.Name),
			Data:   bike.CallbackData(),
		})
	}

	rm := &tele.ReplyMarkup{}

	if len(dockBtns) > 1 && len(dockBtns)%2 == 1 {
		dockBtns = append(dockBtns, tele.Btn{
			Text:   " ",
			Unique: btnKeyTypeIgnore,
		})
	}

	btns := rm.Split(2, dockBtns)
	btns = append([]tele.Row{c.getStationFavButtons(station.Serial)}, btns...)
	btns = append(btns, tele.Row{
		{
			Text:   "🔄 Refresh",
			Unique: btnKeyTypeStation,
			Data:   string(serial) + "|delete_msg",
		},
		{
			Text:   fmt.Sprintf("🆓 %d docks", station.FreeDocks),
			Unique: btnKeyTypeIgnore,
		},
		{
			Text:   "❎ Close",
			Unique: btnKeyTypeCloseMenu,
		},
	})
	rm.Inline(btns...)

	// send station location as main message with buttons of bikes
	return c.Send(&tele.Venue{
		Location: tele.Location{
			Lat: float32(station.Latitude),
			Lng: float32(station.Longitude),
		},
		Title: station.MapTitle(),
	}, rm)
}

func (c *customContext) handleTapBike() error {
	cb := c.Callback()
	if cb == nil {
		return c.Send("No callback")
	}

	return c.sendBikeMessage(cb.Data)
}

func (c *customContext) sendBikeMessage(bikeCallback string) error {
	bike, err := gira.BikeFromCallbackData(bikeCallback)
	if err != nil {
		return err
	}

	// save for re-sending bike after trip interval limit
	c.user.LastSelectedBikeCb = bikeCallback

	btnsRow := []tele.InlineButton{
		{
			Text:   "🔓 Unlock",
			Unique: btnKeyTypeBikeUnlock,
			Data:   bike.CallbackData(),
		},
		{
			Text:   "❌ Cancel",
			Unique: btnKeyTypeCloseMenu,
		},
	}

	return c.Send(bike.TextString()+"\n\nTapping 'Unlock' will start the trip.", &tele.ReplyMarkup{
		InlineKeyboard: [][]tele.InlineButton{btnsRow},
	})
}

func (c *customContext) handleUnlockBike() error {
	cb := c.Callback()
	if cb == nil {
		return c.Send("No callback")
	}

	err, cleanup := c.sendTyping()
	if err != nil {
		return err
	}
	defer cleanup()

	bike, err := gira.BikeFromCallbackData(cb.Data)
	if err != nil {
		return err
	}

	bikeDesc := bike.TextString() + "\n\n"

	if err := c.Edit(bikeDesc + "Unlocking bike..."); err != nil {
		return err
	}

	// What to offer again after the trip interval limit: another bike may have been
	// looked at since.
	c.user.LastSelectedBikeCb = cb.Data

	unlockText := "Unlocked bike, waiting for trip to start.\n" +
		"It might take some time to physically unlock the bike."
	if err := c.gira.StartTrip(c, bike.CommID); errors.Is(err, gira.ErrUnlockUnclear) {
		// The watch finds out whether there is a trip.
		log.Printf("[uid:%d] unclear unlock: %v", c.user.ID, err)
		unlockText = "Gira did not answer properly, checking if the bike unlocked.\n" +
			"Please don't try again yet, this can take up to 2 minutes."
	} else if err != nil {
		return err
	}

	// The watch reads this, so it is saved before the watch starts. The saved trip
	// stays as it is until the new one shows up, as it may still await a rating.
	var watchCtx context.Context
	var stopWatch context.CancelFunc
	err = c.withRiderLock(func() error {
		c.user.CurrentTripMessageID = strconv.Itoa(c.Message().ID)
		// An older watch goes on if this fails.
		if err := c.save(); err != nil {
			return err
		}
		// Stops an older watch, which must not take this message for its own.
		watchCtx, stopWatch = c.newTripWatch()
		return nil
	})
	if err != nil {
		return err
	}

	// The watch outlives this handler, so it gets its own copy of the user.
	watchUser := c.user.snapshot()
	wc, cancel := c.s.newCustomContext(c.Context, &watchUser)

	// Edited before the watch starts, as it edits the same message.
	if err := c.Edit(bikeDesc+unlockText, &tele.ReplyMarkup{}); err != nil {
		log.Printf("[uid:%d] could not update the unlock message: %v", c.user.ID, err)
	}

	go func() {
		defer cancel()
		defer stopWatch()
		if err := wc.watchActiveTrip(watchCtx, bike.Name, ""); err != nil {
			wc.Bot().OnError(fmt.Errorf("watching active trip: %v", err), wc)
		}
	}()

	return nil
}

func (c *customContext) deleteCallbackMessageWithReply() error {
	if c.Message().ReplyTo != nil && !c.Message().ReplyTo.Sender.IsBot {
		if err := c.Bot().Delete(c.Message().ReplyTo); err != nil {
			return err
		}
	}

	return c.Delete()
}

func (c *customContext) deleteCallbackMessage() error {
	return c.Delete()
}

func (c *customContext) respond() error {
	return c.Respond()
}

// newTripWatch cancels the rider's trip watch, if there is one, and returns the
// context for a new one.
func (c *customContext) newTripWatch() (context.Context, context.CancelFunc) {
	// probably no one should have trips longer than a day
	ctx, cancel := context.WithTimeout(context.Background(), 24*time.Hour)

	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	if oldCancel, ok := c.s.activeTripsCancels[c.user.ID]; ok {
		oldCancel()
	}
	c.s.activeTripsCancels[c.user.ID] = cancel
	return ctx, cancel
}

// watchActiveTrip follows a trip until it ends. ctx comes from newTripWatch.
// resumeCode is the trip a restart left behind, or empty if the bike was just
// unlocked.
func (c *customContext) watchActiveTrip(ctx context.Context, bike string, resumeCode gira.TripCode) error {
	log.Printf("[uid:%d] watching active trip", c.user.ID)
	// not using c.Send/Edit/etc here and in callees as it might be called upon start while reloading active trips

	ch := c.gira.WatchTrip(ctx, bike, resumeCode)

	// TODO: check for case with two bikes and fast return

	if resumeCode == "" {
		// first channel pass -- wait for new trip
		if err := c.waitForTripStart(ctx, ch); err != nil {
			return err
		}
	}

	// second channel pass -- look for current trip updates
	for trip := range ch {
		if ctx.Err() != nil {
			// a newer watch took over, this update was still in the channel
			return nil
		}
		log.Printf("[uid:%d] active trip update: %+v", c.user.ID, trip)

		if trip.ErrorCode != 0 {
			return c.reportTripWatchFailure(trip)
		}

		if trip.Code != c.user.CurrentTripCode {
			// got update for some old trip
			continue
		}

		if trip.Finished {
			log.Printf("[uid:%d] active trip finished: %+v", c.user.ID, trip)
			return c.finishTrip(trip, ch)
		}

		if err := c.updateActiveTripMessage(trip); err != nil {
			return err
		}
	}

	return nil
}

// finishTrip tells the rider right away that the trip is over and asks for a
// rating, then adds the trip's details once they come through the channel.
func (c *customContext) finishTrip(trip gira.TripUpdate, ch <-chan gira.TripUpdate) error {
	msg, sendErr := c.Bot().Send(tele.ChatID(c.user.ID), endedTripText(trip))
	if sendErr != nil {
		log.Printf("[uid:%d] could not report the trip end, will try again with the details: %v", c.user.ID, sendErr)
	}

	if err := c.Bot().Delete(c.getActiveTripMsg()); err != nil {
		// not worth losing the rating over
		log.Printf("[uid:%d] could not delete the trip message: %v", c.user.ID, err)
	}

	err := errors.Join(c.forgetTripMessage(), c.withRiderLock(func() error {
		c.user.FinishedTrips++
		if c.user.CurrentTripCode != trip.Code {
			// the next trip has started already
			return nil
		}
		if c.user.CurrentTripRateAwaiting && c.user.RateMessageID != "" {
			// the rider was faster and used /rate
			return nil
		}
		return c.sendRateMsg()
	}))

	// If the details never come, this still takes back the promise of them.
	trip.DetailsPending = false
	for trip = range ch {
		log.Printf("[uid:%d] finished trip details: %+v", c.user.ID, trip)
	}
	if trip.Cost > 0 {
		log.Printf("last trip was not free: %+v", trip)
	}
	if sendErr != nil {
		_, sendErr = c.Bot().Send(tele.ChatID(c.user.ID), endedTripText(trip))
	} else {
		_, sendErr = c.Bot().Edit(msg, endedTripText(trip))
	}
	return errors.Join(err, sendErr)
}

// endedTripText is the message about a finished trip, with the details known so far.
func endedTripText(trip gira.TripUpdate) string {
	text := fmt.Sprintf("Trip ended, thanks for using BetterGiraBot!\n🚲 Bike: %s\n", trip.Bike)
	if !trip.StartDate.IsZero() {
		text += fmt.Sprintf("🕑 Duration: %s\n", trip.PrettyDuration())
	}
	if trip.Distance > 0 {
		text += fmt.Sprintf("📏 Distance: %.1f km\n", trip.Distance/1000)
	}
	if trip.Cost > 0 {
		text += fmt.Sprintf("🤑 Cost: %.2f€, charged to your Gira wallet\n", trip.Cost)
	}
	if trip.DetailsPending {
		text += "⏳ More details will appear here shortly.\n"
	}
	return text
}

// waitForTripStart reads TripUpdates from the channel until the trip the rider
// just unlocked shows up. It then records the trip code and sends the initial
// message.
func (c *customContext) waitForTripStart(ctx context.Context, ch <-chan gira.TripUpdate) error {
	for trip := range ch {
		if ctx.Err() != nil {
			return nil
		}
		log.Printf("[uid:%d] got some current trip: %+v", c.user.ID, trip)

		if trip.ErrorCode != 0 {
			return c.reportTripWatchFailure(trip)
		}

		if trip.Finished || trip.Code == "" {
			// got update for some old trip
			continue
		}

		log.Printf("[uid:%d] active trip started: %+v", c.user.ID, trip)

		var superseded bool // by a newer watch, while waiting for the lock
		err := c.withRiderLock(func() error {
			if superseded = ctx.Err() != nil; superseded {
				return nil
			}
			if c.user.RateMessageID != "" {
				// Only one trip is remembered, so the last one can't be rated any more.
				if _, err := c.Bot().Edit(c.getRateMsg(), "The previous trip was not rated.", &tele.ReplyMarkup{}); err != nil {
					log.Printf("[uid:%d] could not close the last rating message: %v", c.user.ID, err)
				}
			}
			c.resetRating()
			c.user.CurrentTripCode = trip.Code
			c.user.CurrentTripBike = trip.Bike
			return nil
		})
		if err != nil {
			return err
		}

		if superseded {
			return nil
		}

		// found trip, update initial message
		return c.updateActiveTripMessage(trip)
	}
	return nil
}

// reportTripWatchFailure tells the rider that the bot lost track of the trip.
func (c *customContext) reportTripWatchFailure(trip gira.TripUpdate) error {
	log.Printf("[uid:%d] trip watch failed: %+v", c.user.ID, trip)

	msg := "I can't see a trip on this bike. If it did unlock, check the official app before trying again."
	switch trip.ErrorCode {
	case gira.TripErrorStartTimeout:
		msg = "The bike reported a problem while unlocking. " +
			"If it did unlock, check the official app before trying again."
	case gira.TripErrorWatchFailed:
		msg = "I lost track of this trip. Check the official app, and /status once you're logged in again."
	}

	if _, err := c.Bot().Edit(c.getActiveTripMsg(), msg, &tele.ReplyMarkup{}); err != nil {
		log.Printf("[uid:%d] could not update the trip message: %v", c.user.ID, err)
		if _, err := c.Bot().Send(tele.ChatID(c.user.ID), msg); err != nil {
			return err
		}
	}

	// The saved bike stays: it belongs to the saved trip, which can still be rated.
	return c.forgetTripMessage()
}

func (c *customContext) updateActiveTripMessage(trip gira.TripUpdate) error {
	if trip.ErrorCode != 0 {
		return c.reportTripWatchFailure(trip)
	}

	text := fmt.Sprintf(
		"*Active trip*:\n"+
			"🚲 Bike %s\n"+
			"🕑 Duration ≥%s\n"+
			"\n🛟 To get Gira support, call +351 211 163 125.",
		trip.Bike,
		trip.PrettyDuration(),
	)

	// The watch goes on whatever happens to the message: the rider has to hear
	// about the end of the trip.
	id := c.user.CurrentTripMessageID
	if id != "" {
		_, err := c.Bot().Edit(c.getActiveTripMsg(), text, tele.ModeMarkdown)
		if err == nil || errors.Is(err, tele.ErrSameMessageContent) || errors.Is(err, tele.ErrMessageNotModified) {
			return nil
		}
		log.Printf("[uid:%d] could not update the trip message: %v", c.user.ID, err)
		if !strings.Contains(err.Error(), "message to edit not found") {
			return nil
		}
	}

	m, err := c.Bot().Send(tele.ChatID(c.user.ID), text, tele.ModeMarkdown)
	if err != nil {
		log.Printf("[uid:%d] could not send a new trip message: %v", c.user.ID, err)
		return nil
	}
	return c.withRiderLock(func() error {
		if c.user.CurrentTripMessageID == id {
			c.user.CurrentTripMessageID = strconv.Itoa(m.ID)
			return nil
		}
		// a newer unlock has a message of its own
		return c.Bot().Delete(m)
	})
}

// forgetTripMessage drops the saved trip message, unless a newer unlock has
// replaced it already.
func (c *customContext) forgetTripMessage() error {
	id := c.user.CurrentTripMessageID
	return c.withRiderLock(func() error {
		if c.user.CurrentTripMessageID == id {
			c.user.CurrentTripMessageID = ""
		}
		return nil
	})
}

// ratingHandler wraps a handler of a rating button. It only runs for the prompt
// of the rating that is open now, not for one left behind by an earlier trip.
func ratingHandler(f func(cc *customContext) error) func(tele.Context) error {
	return wrapHandler(func(c *customContext) error {
		if c.Callback() == nil {
			return c.Send("No callback")
		}
		return c.withRiderLock(func() error {
			if c.user.State < UserStateLoggedIn {
				// a login started after this tap was let through
				return c.Respond(&tele.CallbackResponse{Text: "Please finish logging in first."})
			}
			if c.user.CurrentTripCode == "" || strconv.Itoa(c.Message().ID) != c.user.RateMessageID {
				if err := c.Edit(&tele.ReplyMarkup{}); err != nil {
					log.Printf("[uid:%d] could not close an old rating message: %v", c.user.ID, err)
				}
				return c.Respond(&tele.CallbackResponse{Text: "This rating is closed."})
			}
			return f(c)
		})
	})
}

// editRating edits the rating message and answers the tap. Telegram refuses an
// edit that changes nothing, which is fine here.
func (c *customContext) editRating(what any, opts ...any) error {
	err := c.Edit(what, opts...)
	if err != nil && !errors.Is(err, tele.ErrSameMessageContent) && !errors.Is(err, tele.ErrMessageNotModified) {
		return err
	}
	if err := c.Respond(); err != nil {
		log.Printf("[uid:%d] could not answer a rating tap: %v", c.user.ID, err)
	}
	return nil
}

func (c *customContext) handleSendRateMsg() error {
	return c.withRiderLock(func() error {
		if c.user.CurrentTripCode == "" {
			return c.Send("There is no finished trip to rate.")
		}
		if !c.user.CurrentTripRateAwaiting {
			// Either the trip is still running, or the bot lost track of it.
			_, err := c.gira.GetActiveTrip(c)
			if err == nil {
				return c.Send("You can rate the trip once it ends.")
			}
			if !errors.Is(err, gira.ErrNoActiveTrip) {
				return err
			}
		}
		return c.sendRateMsg()
	})
}

// sendRateMsg opens the rating of the saved trip. Runs under withRiderLock.
func (c *customContext) sendRateMsg() error {
	// not using c.Send/Edit/etc as it might be called upon start while reloading active trips
	log.Printf("[uid:%d] sending rate message", c.user.ID)

	if !c.user.CurrentTripRateAwaiting {
		c.resetRating()
	}
	// Otherwise this is /rate again: the draft moves to the new message.
	oldID, oldMsg := c.user.RateMessageID, c.getRateMsg()
	c.user.CurrentTripRateAwaiting = true

	m, err := c.Bot().Send(
		tele.ChatID(c.user.ID),
		messageRateTrip,
		getRateButtons(c.user.CurrentTripRating),
	)
	if err != nil {
		return err
	}

	c.user.RateMessageID = strconv.Itoa(m.ID)
	if c.user.State == UserStateWaitingForRateComment {
		c.user.State = UserStateLoggedIn
	}
	if oldID != "" {
		if err := c.Bot().Delete(oldMsg); err != nil {
			log.Printf("[uid:%d] could not delete the old rating message: %v", c.user.ID, err)
		}
	}
	return nil
}

// resetRating forgets the rating draft. Runs under withRiderLock.
func (c *customContext) resetRating() {
	c.user.CurrentTripRating = gira.TripRating{}
	c.user.CurrentTripRateAwaiting = false
	c.user.RateMessageID = ""
	if c.user.State == UserStateWaitingForRateComment {
		c.user.State = UserStateLoggedIn
	}
}

func (c *customContext) handleRateStar() error {
	rating, err := strconv.Atoi(c.Callback().Data)
	if err != nil {
		return err
	}

	c.user.CurrentTripRating.Rating = rating
	return c.editRating(getRateButtons(c.user.CurrentTripRating))
}

func (c *customContext) handleRateReason() error {
	// The buttons are only there for a poor rating.
	if r := c.user.CurrentTripRating.Rating; r > 0 && r <= gira.MaxRatingWithReasons {
		c.user.CurrentTripRating.ToggleReason(c.Callback().Data)
	}
	return c.editRating(getRateButtons(c.user.CurrentTripRating))
}

// getRateButtons returns the rating keyboard. A poor rating also gets a button
// per problem; picking any is optional.
func getRateButtons(rating gira.TripRating) *tele.ReplyMarkup {
	rm := &tele.ReplyMarkup{}
	var btns []tele.Btn
	for i := 0; i < 5; i++ {
		text := "☆"
		if i < rating.Rating {
			text = "⭐️"
		}
		btns = append(btns, tele.Btn{
			Unique: btnKeyTypeRateStar,
			Text:   text,
			Data:   strconv.Itoa(i + 1),
		})
	}
	rows := []tele.Row{btns}
	if rating.Rating > 0 && rating.Rating <= gira.MaxRatingWithReasons {
		var reasons []tele.Btn
		for _, reason := range gira.RatingReasons {
			text := reason.Label
			if slices.Contains(rating.Reasons, reason.Code) {
				text = "✅ " + text
			}
			reasons = append(reasons, tele.Btn{
				Unique: btnKeyTypeRateReason,
				Text:   text,
				Data:   reason.Code,
			})
		}
		rows = append(rows, rm.Split(2, reasons)...)
	}
	rows = append(rows,
		tele.Row{
			{
				Unique: btnKeyTypeRateAddText,
				Text:   "📝 Add comment",
			},
			{
				Unique: btnKeyTypeRateSubmit,
				Text:   "📤 Submit",
			},
		},
	)
	rm.Inline(rows...)
	return rm
}

func (c *customContext) handleRateAddText() error {
	rm := &tele.ReplyMarkup{}
	rm.Inline(tele.Row{{
		Unique: btnKeyTypeRateCommentCancel,
		Text:   "❌ Cancel",
	}})
	if err := c.editRating("Please send your comment regarding the trip", rm); err != nil {
		return err
	}
	c.user.State = UserStateWaitingForRateComment
	return nil
}

func (c *customContext) handleCancelAddComment() error {
	c.user.State = UserStateLoggedIn

	return c.editRating(
		messageRateTrip,
		getRateButtons(c.user.CurrentTripRating),
	)
}

func (c *customContext) handleRateSubmit() error {
	if c.user.CurrentTripRating.Rating == 0 {
		return c.editRating("Please select some stars first", getRateButtons(gira.TripRating{}))
	}

	err, cleanup := c.sendTyping()
	if err != nil {
		return err
	}
	defer cleanup()

	err = c.gira.RateTrip(c, c.user.CurrentTripCode, c.user.CurrentTripBike, c.user.CurrentTripRating)
	if err != nil {
		return err
	}

	stars := strings.Repeat("⭐️", c.user.CurrentTripRating.Rating) + strings.Repeat("☆", 5-c.user.CurrentTripRating.Rating)
	var comment string
	if picked := c.user.CurrentTripRating.PickedReasons(); len(picked) > 0 {
		var labels []string
		for _, reason := range picked {
			labels = append(labels, reason.Label)
		}
		comment = "\nProblems: " + strings.Join(labels, ", ")
	}
	if text := []rune(c.user.CurrentTripRating.Comment); len(text) > 0 {
		// A comment can be as long as a message, leaving no room for the rest.
		if len(text) > maxCommentEcho {
			text = append(text[:maxCommentEcho:maxCommentEcho], '…')
		}
		comment += fmt.Sprintf("\nComment: %s", string(text))
	}

	c.resetRating()
	c.user.CurrentTripCode = ""
	c.user.CurrentTripBike = ""

	// send separate message to clear annoying typing status
	if err := c.Send(fmt.Sprint("Rating submitted, thanks!\n", stars, comment)); err != nil {
		return err
	}

	if err := c.Delete(); err != nil {
		return err
	}

	if !c.user.SentDonateMessage {
		if err := c.Send(messageDonate, tele.ModeMarkdown, tele.NoPreview); err != nil {
			return err
		}
		c.user.SentDonateMessage = true
	}

	return nil
}

// maxCommentEcho is how much of a comment the rating confirmation repeats.
const maxCommentEcho = 1000

const stationMaxFaves = 10

func (c *customContext) handleAddFavorite() error {
	cb := c.Callback()
	if cb == nil {
		return c.Send("No callback")
	}

	serial := gira.StationSerial(cb.Data)
	return c.withRiderLock(func() error {
		if _, ok := c.user.Favorites[serial]; !ok {
			if len(c.user.Favorites) >= stationMaxFaves {
				return c.Send("Too many favorites, remove some first")
			}
			c.user.Favorites[serial] = "⭐️"
		}

		if err := c.updateStationMsgFavoriteButtons(serial); err != nil {
			return err
		}

		return c.Respond(&tele.CallbackResponse{Text: "Added to favorites"})
	})
}

func (c *customContext) handleRemoveFavorite() error {
	cb := c.Callback()
	if cb == nil {
		return c.Send("No callback")
	}

	serial := gira.StationSerial(cb.Data)
	return c.withRiderLock(func() error {
		delete(c.user.Favorites, serial)

		if err := c.updateStationMsgFavoriteButtons(serial); err != nil {
			return err
		}

		return c.Respond(&tele.CallbackResponse{Text: "Removed favorite"})
	})
}

func (c *customContext) updateStationMsgFavoriteButtons(serial gira.StationSerial) error {
	var favBtns []tele.InlineButton
	for _, btn := range c.getStationFavButtons(serial) {
		favBtns = append(favBtns, *btn.Inline())
	}

	rm := *c.Message().ReplyMarkup
	rm.InlineKeyboard[0] = favBtns
	return c.Edit(&rm)
}

func (c *customContext) getStationFavButtons(serial gira.StationSerial) tele.Row {
	favRow := tele.Row{
		tele.Btn{
			Unique: btnKeyTypeAddFav,
			Text:   "⭐️ Add to favorites",
			Data:   string(serial),
		},
	}
	if name := c.user.Favorites[serial]; name != "" {
		favRow = tele.Row{
			tele.Btn{
				Unique: btnKeyTypeRenameFav,
				Text:   fmt.Sprintf("✏️ Rename [%s]", name),
				Data:   string(serial),
			},
			tele.Btn{
				Unique: btnKeyTypeRemoveFav,
				Text:   "❌ Remove fav",
				Data:   string(serial),
			},
		}
	}
	return favRow
}

func (c *customContext) handleRenameFavorite() error {
	if err := c.Send("Please send new name for this station (1-2 emojis tops)"); err != nil {
		return err
	}
	c.user.EditingStationFav = gira.StationSerial(c.Callback().Data)
	c.user.State = UserStateWaitingForFavName
	return nil
}

func (c *customContext) handleShowMapLegacy() error {
	return c.Send("This map button is no longer used. Yay, shorter menu!", menu)
}

func (c *customContext) handleShowFavorites() error {
	if len(c.user.Favorites) == 0 {
		return c.Send("No favorites yet, add some from station view")
	}

	err, cleanup := c.sendStationLoader()
	if err != nil {
		return err
	}
	defer cleanup()

	var stations []gira.Station
	for serial := range c.user.Favorites {
		s, err := c.gira.GetStationCached(c, serial)
		if err != nil {
			// A station Gira has since retired must not take the whole list
			// down with it, or the favorite becomes impossible to remove.
			log.Printf("[uid:%d] skipping favorite station %s: %v", c.user.ID, serial, err)
			continue
		}
		stations = append(stations, s)
	}

	stations = slices.DeleteFunc(stations, func(i gira.Station) bool {
		return i.Status != gira.AssetStatusActive
	})

	if len(stations) == 0 {
		return c.Send("None of your favorite stations are available right now")
	}

	slices.SortFunc(stations, func(i, j gira.Station) int {
		// first. compare by their label
		if c := cmp.Compare(c.user.Favorites[i.Serial], c.user.Favorites[j.Serial]); c != 0 {
			return c
		}
		// then, just by number
		return cmp.Compare(i.Number(), j.Number())
	})

	return c.sendStationList(stations, nil)
}

func (c *customContext) handleDebug() error {
	return c.runDebug(c.Text())
}

func (c *customContext) handleDebugRetry() error {
	if c.Callback() == nil {
		return c.Send("No callback")
	}

	if c.Message().ReplyTo == nil {
		return c.Send("No reply, can't retry")
	}

	return c.runDebug(c.Message().ReplyTo.Text)
}

func (c *customContext) runDebug(text string) error {
	defer func() {
		if err := recover(); err != nil {
			log.Println("panic in debug handler:", err)
			_ = c.Send(fmt.Sprintf("Panic: %v", err))
		}
	}()

	// remove /debug command
	_, text, _ = strings.Cut(text, " ")
	// split args for easier parsing
	args := strings.Split(text, " ")
	log.Printf("running debug command: %+v", args)

	getAccessToken := func() (string, error) {
		session, err := c.getSessionSource().Session(false)
		if err != nil {
			return "", err
		}
		return session.AccessToken, nil
	}

	handlers := map[string]func() (any, error){
		"user": func() (any, error) {
			return c.user, nil
		},
		"session": func() (any, error) {
			session, err := c.getSessionSource().Session(false)
			if err != nil {
				return nil, err
			}
			redacted := *session
			redacted.AccessToken = "<redacted>"
			redacted.RefreshToken = "<redacted>"
			return redacted, nil
		},
		"token": func() (any, error) {
			return getAccessToken()
		},
		"refresh": func() (any, error) {
			session, err := c.getSessionSource().Session(true)
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"expiry":         session.Expiry,
				"refresh_expiry": session.RefreshExpiry,
			}, nil
		},
		"client": func() (any, error) {
			return c.gira.GetClientInfo(c)
		},
		"stations": func() (any, error) {
			return c.gira.GetStations(c)
		},
		"station": func() (any, error) {
			if len(args) == 1 {
				return "missing station serial", nil
			}
			serial := gira.StationSerial(args[1])
			station, err := c.gira.GetStation(c, serial)
			if err != nil {
				return nil, err
			}
			bikes, err := c.gira.GetStationBikes(c, serial)
			return map[string]any{"station": station, "bikes": bikes}, err
		},
		"stationByNumber": func() (any, error) {
			if len(args) == 1 {
				return "missing station number", nil
			}
			ss, err := c.gira.GetStations(c)
			if err != nil {
				return nil, err
			}
			for _, s := range ss {
				if s.Number() == args[1] {
					bikes, err := c.gira.GetStationBikes(c, s.Serial)
					return map[string]any{
						"station": s,
						"bikes":   bikes,
					}, err
				}
			}
			return "station not found", nil
		},
		"bike": func() (any, error) {
			if len(args) == 1 {
				return "missing bike name", nil
			}
			return c.gira.GetBike(c, args[1])
		},
		"activeTrip": func() (any, error) {
			return c.gira.GetActiveTrip(c)
		},
		"trip": func() (any, error) {
			if len(args) == 1 {
				return "missing trip code", nil
			}
			return c.gira.GetTrip(c, gira.TripCode(args[1]))
		},
		"tripHistory": func() (any, error) {
			if len(args) < 3 {
				return "missing page and pageSize", nil
			}
			page, _ := strconv.Atoi(args[1])
			pageSize, _ := strconv.Atoi(args[2])
			return c.gira.GetTripHistory(c, page, pageSize)
		},
		"doStart": func() (any, error) {
			if len(args) == 1 {
				return "missing bike communication id", nil
			}
			return nil, c.gira.StartTrip(c, args[1])
		},
		"doRateTrip": func() (any, error) {
			args := strings.SplitN(text, " ", 5)
			if len(args) < 5 {
				return "missing trip code, bike name, rating and comment", nil
			}
			rating, _ := strconv.Atoi(args[3])
			req := gira.TripRating{
				Rating:  rating,
				Comment: args[4],
			}
			return nil, c.gira.RateTrip(c, gira.TripCode(args[1]), args[2], req)
		},
		"watchTrip": func() (any, error) {
			if len(args) == 1 {
				return "missing duration", nil
			}

			dur, err := time.ParseDuration(args[1])
			if err != nil {
				return nil, err
			}

			ctx, cancel := context.WithTimeout(context.Background(), dur)
			defer cancel()

			for trip := range c.gira.WatchTrip(ctx, c.user.CurrentTripBike, "") {
				_ = c.Send(fmt.Sprintf("Current trip: `%+v`", trip), tele.ModeMarkdown)
			}

			return nil, nil
		},
		"metrics": func() (any, error) {
			ms, _ := prometheus.DefaultGatherer.Gather()
			ms = slices.DeleteFunc(ms, func(i *dto.MetricFamily) bool {
				return !strings.HasPrefix(*i.Name, "gira")
			})
			res := map[string]any{}
			for _, m := range ms {
				res[*m.Name] = m.Metric[0].Counter.Value
			}
			return res, nil
		},
		"sql": func() (any, error) {
			args := strings.SplitN(text, " ", 2)
			if len(args) < 2 {
				return "missing query", nil
			}

			rows, err := c.s.db.Raw(args[1]).Rows()
			if err != nil {
				return nil, err
			}

			var res []map[string]any
			for rows.Next() {
				var row map[string]any
				if err := c.s.db.ScanRows(rows, &row); err != nil {
					return nil, err
				}
				res = append(res, row)
			}
			if len(res) == 1 {
				return res[0], nil
			}
			return res, nil
		},
		"broadcast": func() (any, error) {
			args := strings.SplitN(text, " ", 3)
			if len(args) < 3 {
				return "usage: broadcast id1,id2,id3 message (may be multiline)", nil
			}
			ids := strings.Split(args[1], ",")
			msg := args[2]
			var errs []error
			for _, idStr := range ids {
				id, _ := strconv.Atoi(idStr)
				if _, err := c.Bot().Send(tele.ChatID(id), msg, tele.NoPreview, tele.ModeMarkdown); err != nil {
					errs = append(errs, fmt.Errorf("id %d: %w", id, err))
				}
				time.Sleep(100 * time.Millisecond)
			}
			if len(errs) > 0 {
				return "", fmt.Errorf("failed sending to some users: %v", errs)
			}
			return "ok", nil
		},
	}
	replyTo := c.Message()
	if replyTo.ReplyTo != nil {
		// if this function was called as a retry callback, reply to the original message
		replyTo = replyTo.ReplyTo
	}

	rm := &tele.ReplyMarkup{
		InlineKeyboard: [][]tele.InlineButton{{
			{
				Unique: btnKeyTypeRetryDebug,
				Text:   "Retry",
			},
			{
				Unique: btnKeyTypeCloseMenuKeepReply,
				Text:   "Close",
			},
		}},
	}

	help := func() error {
		var lines []string
		for k := range handlers {
			lines = append(lines, fmt.Sprintf("`/debug %s`\n\n", k))
		}
		slices.Sort(lines)
		res := "Invalid debug command. Options:\n\n" + strings.Join(lines, "")
		_, err := c.Bot().Reply(replyTo, res, tele.ModeMarkdown, rm)
		return err
	}

	if len(args) == 0 {
		return help()
	}

	handler, ok := handlers[args[0]]
	if !ok {
		return help()
	}

	val, err := handler()
	if err != nil {
		return err
	}

	var valStr []byte
	switch v := val.(type) {
	case string:
		valStr = []byte(v)
	case []byte:
		valStr = v
	default:
		valStr, err = json.MarshalIndent(val, "", "  ")
		if err != nil {
			return err
		}
	}

	const chunk = 4000
	for off := 0; off < len(valStr); off += chunk {
		end := off + chunk
		if end > len(valStr) {
			end = len(valStr)
		}
		if _, err := c.Bot().Reply(
			replyTo,
			fmt.Sprintf("```json\n%s```", valStr[off:end]),
			tele.ModeMarkdown,
			rm,
		); err != nil {
			return err
		}
	}
	return nil
}
