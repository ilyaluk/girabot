package gira

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/ilyaluk/girabot/internal/firestore"
	"github.com/ilyaluk/girabot/internal/vaimoo"
)

// Variables for the tests only.
var (
	// tripPendingInterval is how often the backend is asked about a trip that
	// has not started yet, tripActiveInterval how often about a running one.
	tripPendingInterval = 3 * time.Second
	tripActiveInterval  = 15 * time.Second

	// bikeInterval is how often the bike is looked at in between, as it shows the
	// end of a trip first.
	bikeInterval = 3 * time.Second
)

const (
	// tripStartTimeout is how long a bike gets to report a started trip before
	// the unlock counts as failed.
	tripStartTimeout = 2 * time.Minute

	// tripMaxPollErrors is how many failed polls in a row end the watch. The
	// backend is flaky enough that a single failure means nothing.
	tripMaxPollErrors = 20

	// bikeStateLocked is the lock state a bike reports once it is docked.
	bikeStateLocked = "LOCKED"
)

const (
	// TripErrorStartTimeout is the code a bike reports when an unlock timed out
	// on its side.
	TripErrorStartTimeout = 100
	// TripErrorNotStarted is reported when no trip appeared after an unlock.
	TripErrorNotStarted = -1
	// TripErrorWatchFailed is reported when the trip can no longer be followed.
	TripErrorWatchFailed = -2
)

// finishedTripDelays are the waits between attempts to read the record of a trip
// that just ended. The rider knows about the end by then, so there is no rush.
var finishedTripDelays = []time.Duration{
	2 * time.Second, 3 * time.Second, 5 * time.Second,
	10 * time.Second, 20 * time.Second, 20 * time.Second,
}

// finishedTripTimeout bounds all the attempts together, as a struggling backend
// can take most of a minute to fail a single one.
const finishedTripTimeout = 90 * time.Second

var (
	tripWatchesCnt = promauto.NewCounter(prometheus.CounterOpts{Name: "gira_trip_watches_total"})
	tripPollsCnt   = promauto.NewCounter(prometheus.CounterOpts{Name: "gira_trip_polls_total"})
	tripErrorsCnt  = promauto.NewCounter(prometheus.CounterOpts{Name: "gira_trip_poll_errors_total"})
)

// WatchTrip follows the rider's trip until it ends and reports what it sees.
//
// The backend has no push channel, so the trip endpoint is polled, and that
// endpoint is the only thing allowed to decide whether a trip is running. The
// bike publishes its own state to Firestore sooner, so it is read more often, and
// the trip is checked at once when the bike looks returned.
//
// bikeHint names the bike that was just unlocked, resumeCode the trip a restart
// left behind. A finished trip is reported twice: at once with DetailsPending set,
// then with what its record says. The last update on the returned channel is
// either that or an ErrorCode, unless ctx ends first. The channel is then closed.
func (c *Client) WatchTrip(ctx context.Context, bikeHint string, resumeCode TripCode) <-chan TripUpdate {
	tripWatchesCnt.Inc()
	ch := make(chan TripUpdate, 16)

	go func() {
		defer close(ch)
		c.watchTrip(ctx, bikeHint, resumeCode, ch)
	}()

	return ch
}

func (c *Client) watchTrip(ctx context.Context, bikeHint string, resumeCode TripCode, ch chan<- TripUpdate) {
	send := func(u TripUpdate) {
		select {
		case ch <- u:
		case <-ctx.Done():
		}
	}

	bike := bikeHint
	watchStart := time.Now()

	var (
		confirmed    bool
		endSignalled bool
		code         TripCode
		startDate    time.Time
		pollErrors   int
		bikeErrors   int

		// A bike keeps the error code of whoever rode it last, so only a change
		// seen while watching says anything about this trip.
		bikeErrorCode    *int
		bikeErrorKnown   bool
		bikeErrorChanged bool
	)

	readBike := func() {
		if bike == "" {
			return
		}
		doc, found, err := c.getBikeDoc(ctx, bike)
		switch {
		case err != nil:
			bikeErrors++
			if bikeErrors == 1 {
				log.Printf("gira: bike %s lookup failed: %v", bike, err)
			}
		case found:
			bikeErrors = 0
			if bikeErrorKnown && !sameErrorCode(bikeErrorCode, doc.TripErrorCode) {
				// No code or a zero one means that the error was cleared.
				bikeErrorChanged = doc.TripErrorCode != nil && *doc.TripErrorCode != 0
				if bikeErrorChanged {
					log.Printf("gira: bike %s reported error code %d", bike, *doc.TripErrorCode)
				}
			}
			bikeErrorCode, bikeErrorKnown = doc.TripErrorCode, true

			endSignalled = confirmed && doc.TripVehicleState != nil &&
				*doc.TripVehicleState == bikeStateLocked && doc.TripId == nil
		}
	}

	for {
		tripPollsCnt.Inc()

		readBike()

		trip, err := c.GetActiveTrip(ctx)
		switch {
		case err == nil:
			pollErrors = 0

			watched := code
			if watched == "" {
				watched = resumeCode
			}
			if watched != "" && trip.Code != watched {
				// The rider is on another trip already, so this one is over.
				log.Printf("gira: trip %s ended, trip %s is active now", watched, trip.Code)
				c.sendFinishedTrip(ctx, watched, bike, startDate, send)
				return
			}

			confirmed = true
			bikeErrorChanged = false
			code = trip.Code
			if trip.BikeName != "" {
				bike = trip.BikeName
			}
			if !trip.StartDate.IsZero() {
				startDate = trip.StartDate
			} else if startDate.IsZero() {
				startDate = watchStart
			}

			send(TripUpdate{Code: code, Bike: bike, StartDate: startDate})

		case errors.Is(err, ErrNoActiveTrip):
			pollErrors = 0
			switch {
			case confirmed:
				log.Printf("gira: trip %s ended", code)
				c.sendFinishedTrip(ctx, code, bike, startDate, send)
				return

			case resumeCode != "":
				log.Printf("gira: trip %s ended while the bot was away", resumeCode)
				c.sendFinishedTrip(ctx, resumeCode, bike, startDate, send)
				return

			case bikeErrorChanged && bikeErrorCode != nil:
				log.Printf("gira: bike %s failed to start a trip, code %d", bike, *bikeErrorCode)
				send(TripUpdate{Bike: bike, ErrorCode: *bikeErrorCode})
				return

			case time.Since(watchStart) > tripStartTimeout:
				log.Printf("gira: no trip started for bike %s within %v", bike, tripStartTimeout)
				send(TripUpdate{Bike: bike, ErrorCode: TripErrorNotStarted})
				return
			}

		case errors.Is(err, ErrNotLoggedIn), errors.Is(err, vaimoo.ErrInvalidRefreshToken):
			log.Printf("gira: stopping trip watch: %v", err)
			send(TripUpdate{Code: code, Bike: bike, ErrorCode: TripErrorWatchFailed})
			return

		default:
			tripErrorsCnt.Inc()
			pollErrors++
			log.Printf("gira: trip poll failed (%d in a row): %v", pollErrors, err)
			if pollErrors >= tripMaxPollErrors {
				log.Printf("gira: giving up on trip %s after %d failed polls", code, pollErrors)
				send(TripUpdate{Code: code, Bike: bike, ErrorCode: TripErrorWatchFailed})
				return
			}
		}

		if !confirmed || endSignalled {
			if !sleep(ctx, tripPendingInterval) {
				return
			}
			continue
		}
		for waited := time.Duration(0); waited < tripActiveInterval && !endSignalled; waited += bikeInterval {
			if waited > 0 {
				readBike()
				if endSignalled {
					break
				}
			}
			if !sleep(ctx, bikeInterval) {
				return
			}
		}
	}
}

// sleep waits for d and reports whether ctx is still good.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-time.After(d):
		return true
	case <-ctx.Done():
		return false
	}
}

func sameErrorCode(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// sendFinishedTrip reports the end of a trip right away, as the rider may be
// waiting at the station to know that the bike was returned. The details follow.
func (c *Client) sendFinishedTrip(ctx context.Context, code TripCode, bike string, startDate time.Time, send func(TripUpdate)) {
	trip := TripUpdate{
		Code:      code,
		Bike:      bike,
		Finished:  true,
		StartDate: startDate,
		EndDate:   time.Now(),
	}

	pending := trip
	pending.DetailsPending = true
	send(pending)

	send(c.withDetails(ctx, trip))
}

// withDetails fills in a finished trip from its record. The backend takes a while
// to file it, so it is asked a few times.
func (c *Client) withDetails(ctx context.Context, res TripUpdate) TripUpdate {
	code := res.Code

	ctx, cancel := context.WithTimeout(ctx, finishedTripTimeout)
	defer cancel()

	for attempt := 0; ; attempt++ {
		t, err := c.GetTrip(ctx, code)
		if err == nil {
			// Until the trip is filed, its record is missing or incomplete.
			res = res.withRecord(t)
			if !t.EndDate.IsZero() && !res.StartDate.IsZero() && t.Distance > 0 {
				return res
			}
		}

		if errors.Is(err, ErrNotLoggedIn) || errors.Is(err, vaimoo.ErrInvalidRefreshToken) ||
			attempt == len(finishedTripDelays) {
			log.Printf("gira: record of finished trip %s is incomplete, last error: %v", code, err)
			return res
		}

		select {
		case <-time.After(finishedTripDelays[attempt]):
		case <-ctx.Done():
			return res
		}
	}
}

// withRecord fills in what the backend's own record of the trip knows, keeping
// what it leaves out.
func (u TripUpdate) withRecord(t Trip) TripUpdate {
	if t.Cost > 0 {
		u.Cost = t.Cost
	}
	if t.Distance > 0 {
		u.Distance = t.Distance
	}
	if !t.StartDate.IsZero() {
		u.StartDate = t.StartDate
	}
	if !t.EndDate.IsZero() {
		u.EndDate = t.EndDate
	}
	if t.BikeName != "" {
		u.Bike = t.BikeName
	}
	return u
}

// getBikeDoc reads one bike document by the plate printed on its frame.
func (c *Client) getBikeDoc(ctx context.Context, name string) (innerBike, bool, error) {
	var inner []innerBike
	err := c.fs.Query(ctx, bikesCollection, []firestore.Filter{
		firestore.Equal("Tenant", vaimoo.Tenant),
		firestore.Equal("VisualId", strings.ToUpper(strings.TrimSpace(name))),
	}, &inner)
	if err != nil {
		return innerBike{}, false, err
	}
	if len(inner) == 0 {
		return innerBike{}, false, nil
	}
	return inner[0], true, nil
}
