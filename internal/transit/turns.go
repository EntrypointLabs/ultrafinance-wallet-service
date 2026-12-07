// Fair turns for the executor. Each round reads the page of open movements after the one it read last, starting
// over once a page comes back short, so movements that wait on Circle at the front never starve newer ones.
// Movements whose step failed sit out their wait in work_backoff, shared by every replica.

package transit

import (
	"sync"
	"time"

	"github.com/google/uuid"
)

// backoffPrefix starts the work_backoff key of a movement the executor failed on.
const backoffPrefix = "transit:movement:"

// queued is an open movement as the executor pages through them.
type queued struct {
	ID        uuid.UUID `bun:"id"`
	CreatedAt time.Time `bun:"created_at"`
}

// turnCursor is the last movement a round read; the zero cursor starts from the oldest.
type turnCursor struct {
	At time.Time
	ID uuid.UUID
}

// turns remembers where the executor's last round stopped.
type turns struct {
	mu     sync.Mutex
	cursor turnCursor
}

// after returns the cursor the next round starts after.
func (t *turns) after() turnCursor {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cursor
}

// advance moves the cursor to the last movement of a full page, or back to the start after a short one.
func (t *turns) advance(page []queued, limit int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(page) == 0 || len(page) < limit {
		t.cursor = turnCursor{}
		return
	}
	last := page[len(page)-1]
	t.cursor = turnCursor{At: last.CreatedAt, ID: last.ID}
}
