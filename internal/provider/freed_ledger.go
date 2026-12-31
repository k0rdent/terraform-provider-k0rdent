package provider

import (
	"sync"
	"time"
)

const (
	quotaNodes   = "node_count"
	quotaStorage = "storage_gib"

	// freedWindow is how long after a delete its quota can still be on its way
	// back. The platform releases it seconds after the object answers 404, and
	// a refused create says nothing about when.
	freedWindow = time.Minute
)

// freedCapacity is what one finished delete of this run gives back.
type freedCapacity struct {
	kind, region, project string

	amounts map[string]int64
	at      time.Time
}

// freedLedger holds the deletes this run finished. Terraform runs one provider
// process per provider block and command, so it never covers another alias or
// an earlier run.
type freedLedger struct {
	mu    sync.Mutex
	freed []freedCapacity
}

func (l *freedLedger) add(f freedCapacity) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f.at = time.Now()
	l.freed = append(l.freed, f)
}

// recent returns the deletes that finished within the window.
func (l *freedLedger) recent() (recent []freedCapacity) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, f := range l.freed {
		if time.Since(f.at) < freedWindow {
			recent = append(recent, f)
		}
	}
	return recent
}
