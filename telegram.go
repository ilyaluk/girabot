package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	tele "gopkg.in/telebot.v3"
)

// telegramSettings returns bot settings for talking to Telegram directly with a
// token or, when apiURL is set, through a proxy that adds the token itself.
func telegramSettings(apiURL, token, username string) (tele.Settings, error) {
	transport := &http.Transport{
		MaxIdleConnsPerHost: 100,
	}

	if apiURL == "" {
		return tele.Settings{
			Token:  token,
			Client: &http.Client{Transport: transport},
		}, nil
	}

	if u, err := url.Parse(apiURL); err != nil || u.Scheme == "" || u.Host == "" {
		return tele.Settings{}, fmt.Errorf("bad -telegram-api-url %q", apiURL)
	}
	if username == "" {
		// Nothing else tells which bot is behind the proxy.
		return tele.Settings{}, errors.New("-telegram-api-url needs -bot-username")
	}

	apiURL = strings.TrimRight(apiURL, "/")
	return tele.Settings{
		URL:    apiURL,
		Client: &http.Client{Transport: &tokenlessTransport{base: transport, apiURL: apiURL}},
	}, nil
}

// tokenlessTransport drops the "/bot<token>" part telebot puts in front of every
// method, as the proxy expects just the method. The token is empty here.
type tokenlessTransport struct {
	base   http.RoundTripper
	apiURL string
}

func (t *tokenlessTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	method, ok := strings.CutPrefix(req.URL.String(), t.apiURL+"/bot/")
	if !ok {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, fmt.Errorf("unexpected telegram request to %s", req.URL.Path)
	}

	u, err := url.Parse(t.apiURL + "/" + method)
	if err != nil {
		if req.Body != nil {
			req.Body.Close()
		}
		return nil, err
	}

	// a RoundTripper must not modify the request it was given
	req = req.Clone(req.Context())
	req.URL = u
	return t.base.RoundTrip(req)
}

// checkBotUsername guards against running with another bot's credentials.
func checkBotUsername(me *tele.User, want string) error {
	if want == "" {
		return nil
	}
	if me == nil || !strings.EqualFold(me.Username, strings.TrimPrefix(want, "@")) {
		got := "<unknown>"
		if me != nil {
			got = me.Username
		}
		return fmt.Errorf("running as bot %q, expected %q", got, want)
	}
	return nil
}

// redactToken removes the bot token from a message. There is none to remove when
// a proxy adds it, and replacing an empty string would garble the message.
func redactToken(msg, token string) string {
	if token == "" {
		return msg
	}
	return strings.ReplaceAll(msg, token, "<token>")
}

// stoppablePoller works around telebot's webhook closing the stop channel that
// Bot.Start closes as well, which panics on every shutdown.
type stoppablePoller struct {
	tele.Poller
}

func (p stoppablePoller) Poll(b *tele.Bot, dest chan tele.Update, stop chan struct{}) {
	// The webhook gets a channel of its own to close. It is never told to stop:
	// without a listener it has nothing to clean up, and the process is exiting.
	go p.Poller.Poll(b, dest, make(chan struct{}))
	<-stop
}
