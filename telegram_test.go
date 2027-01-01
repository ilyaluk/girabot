package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	tele "gopkg.in/telebot.v3"
)

func TestTelegramSettingsThroughProxy(t *testing.T) {
	for _, base := range []string{"", "/", "/some/path"} {
		t.Run("base "+base, func(t *testing.T) {
			var paths []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				paths = append(paths, r.URL.Path)
				body, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/sendMessage") {
					if !strings.Contains(string(body), "hello") {
						t.Errorf("request body was lost: %q", body)
					}
					io.WriteString(w, `{"ok":true,"result":{"message_id":1}}`)
					return
				}
				io.WriteString(w, `{"ok":true,"result":{"id":42,"username":"TestBot"}}`)
			}))
			defer srv.Close()

			// a token from the environment must not be sent to the proxy
			settings, err := telegramSettings(srv.URL+base, "123:secret", "TestBot")
			if err != nil {
				t.Fatal(err)
			}
			b, err := tele.NewBot(settings)
			if err != nil {
				t.Fatal(err)
			}
			if b.Me.ID != 42 {
				t.Errorf("got bot %+v", b.Me)
			}
			if _, err := b.Send(tele.ChatID(1), "hello"); err != nil {
				t.Fatal(err)
			}

			prefix := strings.TrimRight(base, "/")
			want := prefix + "/getMe " + prefix + "/sendMessage"
			if got := strings.Join(paths, " "); got != want {
				t.Errorf("got requests to %q, want %q", got, want)
			}
		})
	}
}

func TestTelegramSettingsDirect(t *testing.T) {
	settings, err := telegramSettings("", "123:secret", "")
	if err != nil {
		t.Fatal(err)
	}
	if settings.Token != "123:secret" || settings.URL != "" {
		t.Errorf("got token %q, url %q", settings.Token, settings.URL)
	}
}

func TestTelegramSettingsErrors(t *testing.T) {
	if _, err := telegramSettings("https://proxy.example", "", ""); err == nil {
		t.Error("a proxy without an expected username should be refused")
	}
	if _, err := telegramSettings("proxy.example", "", "TestBot"); err == nil {
		t.Error("a URL without a scheme should be refused")
	}
}

func TestCheckBotUsername(t *testing.T) {
	me := &tele.User{Username: "TestBot"}
	for _, want := range []string{"", "TestBot", "@TestBot", "testbot"} {
		if err := checkBotUsername(me, want); err != nil {
			t.Errorf("%q: unexpected error: %v", want, err)
		}
	}
	if err := checkBotUsername(me, "OtherBot"); err == nil {
		t.Error("another bot should be refused")
	}
	if err := checkBotUsername(nil, "TestBot"); err == nil {
		t.Error("an unknown bot should be refused")
	}
}

func TestRedactToken(t *testing.T) {
	if got := redactToken("Post /bot123:secret/getMe", "123:secret"); got != "Post /bot<token>/getMe" {
		t.Errorf("got %q", got)
	}
	if got := redactToken("some error", ""); got != "some error" {
		t.Errorf("an empty token garbled the message: %q", got)
	}
}

func TestWebhookStop(t *testing.T) {
	// exits the process otherwise
	oldFailed := webhookFailed
	webhookFailed = func() {}
	defer func() { webhookFailed = oldFailed }()

	for name, response := range map[string]string{
		"webhook set":    `{"ok":true,"result":true}`,
		"webhook failed": `{"ok":false,"error_code":400,"description":"Bad Request: bad webhook"}`,
	} {
		t.Run(name, func(t *testing.T) {
			called := make(chan struct{}, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, response)
				called <- struct{}{}
			}))
			defer srv.Close()

			b, err := tele.NewBot(tele.Settings{
				URL:     srv.URL,
				Offline: true,
				OnError: func(error, tele.Context) {},
				Poller: stoppablePoller{&tele.Webhook{
					Endpoint: &tele.WebhookEndpoint{PublicURL: "https://bot.example/webhook"},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}

			stopped := make(chan struct{})
			go func() {
				b.Start()
				close(stopped)
			}()
			<-called
			b.Stop()

			select {
			case <-stopped:
			case <-time.After(5 * time.Second):
				t.Fatal("the bot did not stop")
			}
		})
	}
}
