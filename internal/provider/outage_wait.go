package provider

import (
	"net/http"
	"sync"
	"time"
)

const (
	// longestOutagePause caps the growing pause between two tries.
	longestOutagePause = time.Minute
	// fullOutage is a wait that shows the platform isn't coming back soon. It's
	// the five minutes of a webhook subscription, less its last tries.
	fullOutage = 4 * time.Minute
	// maxDeleteAsks is how often a delete whose answer gets lost goes out, however
	// long the outage.
	maxDeleteAsks = 3
	// triesAfterFullOutage is how often a cluster's delete whose answer gets lost
	// goes out once the run has sat through a full outage. The transport sends the
	// other kinds' deletes as often.
	triesAfterFullOutage = 7
	// pauseAfterFullOutage is the pause between those. All of them cover the
	// minute that the transport's own pauses can take.
	pauseAfterFullOutage = 10 * time.Second
)

// destroyOutageLimit is the OutageLimit a configured provider starts with. Zero
// is longestOutage. The model replays shorten it to the tries a delete is owed.
var destroyOutageLimit time.Duration

// outageWait says how a destroy waits for an outage to end.
type outageWait struct {
	// poll is the first pause.
	poll time.Duration
	// limit is zero for longestOutage.
	limit time.Duration
	// full is shared by the run's destroys.
	full *fullOutages
}

// fullOutages counts the full outages that destroys of this run sat through.
// Terraform goes on with the other objects, and each would wait as long for a
// platform that's still gone. One service can fail alone, so an answered delete
// shows only for its own kind of object that the platform is back.
type fullOutages struct {
	mu    sync.Mutex
	count int
	// answered is the count at the last answered delete of each kind.
	answered map[string]int
}

func (f *fullOutages) add() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.count++
}

func (f *fullOutages) answer(kind string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.answered == nil {
		f.answered = map[string]int{}
	}
	f.answered[kind] = f.count
}

// spent reports whether no delete of kind was answered since the last full outage.
func (f *fullOutages) spent(kind string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count > f.answered[kind]
}

func outageStatus(status int) bool {
	switch status {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}
