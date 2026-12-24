package issueai

import "github.com/eimsound/lazy-observe/internal/errortrack"

// Event holds a decoded symbolicated error event alongside its raw payload and
// extracted context map for issue investigation.
type Event struct {
	Event    errortrack.Event
	Raw      map[string]any
	Contexts map[string]any
}
