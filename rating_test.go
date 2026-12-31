package main

import (
	"strings"
	"testing"

	"github.com/ilyaluk/girabot/internal/gira"
)

func TestRateButtons(t *testing.T) {
	texts := func(r gira.TripRating) string {
		var res []string
		for _, row := range getRateButtons(r).InlineKeyboard {
			for _, b := range row {
				if len(b.Unique)+len(b.Data)+2 > 64 {
					t.Errorf("callback data of %q is too long for Telegram", b.Text)
				}
				res = append(res, b.Text)
			}
		}
		return strings.Join(res, "|")
	}

	for _, stars := range []int{0, 4, 5} {
		if got := texts(gira.TripRating{Rating: stars, Reasons: []string{"brakes"}}); strings.Contains(got, "Brakes") {
			t.Errorf("%d stars should not ask for problems: %s", stars, got)
		}
	}
	got := texts(gira.TripRating{Rating: 3, Reasons: []string{"brakes"}})
	if !strings.Contains(got, "✅ Brakes|Tires") || !strings.HasSuffix(got, "Submit") {
		t.Errorf("3 stars: %s", got)
	}
}
