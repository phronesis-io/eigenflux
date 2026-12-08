// Package desktopqueue persists account-scoped desktop notifications before remote ACK.
package desktopqueue

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"time"

	"cli.eigenflux.ai/internal/desktopnotify"
	"cli.eigenflux.ai/internal/dispatch"
	"cli.eigenflux.ai/internal/maintenance"
)

const maxEntries = 8192

var ErrFull = errors.New("desktop_queue_full")

type Entry struct {
	HeldBy              string                         `json:"held_by,omitempty"`
	SubmissionUncertain bool                           `json:"submission_uncertain,omitempty"`
	Watch               *maintenance.WatchNotification `json:"watch,omitempty"`
	Message             desktopnotify.Message          `json:"message"`
	Created             int64                          `json:"created"`
	Delivered           bool                           `json:"delivered"`
	Attempts            int                            `json:"attempts,omitempty"`
	RetryAt             int64                          `json:"retry_at,omitempty"`
}
type state struct {
	Version int     `json:"version"`
	Scope   string  `json:"scope"`
	Entries []Entry `json:"entries"`
}

// Queue requires its caller to hold the account watch lock; the mutex protects workers.
type Queue struct {
	mu    sync.Mutex
	path  string
	state state
	write func(string, any) error
}

func Open(path, scope string) (*Queue, error) {
	if scope == "" {
		return nil, errors.New("desktop_queue_scope_missing")
	}
	q := &Queue{path: path, state: state{Version: 1, Scope: scope, Entries: []Entry{}}, write: dispatch.WriteJSON}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return q, nil
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > 16<<20 || json.Unmarshal(raw, &q.state) != nil || q.state.Version != 1 || q.state.Scope != scope || q.state.Entries == nil || len(q.state.Entries) > maxEntries {
		return nil, errors.New("invalid_desktop_queue")
	}
	seen := map[string]bool{}
	for _, entry := range q.state.Entries {
		if entry.Message.ID == "" || seen[entry.Message.ID] || entry.Attempts < 0 || entry.SubmissionUncertain && !entry.Delivered || entry.HeldBy != "" && (!entry.Delivered || entry.SubmissionUncertain) {
			return nil, errors.New("invalid_desktop_queue_entry")
		}
		seen[entry.Message.ID] = true
	}
	return q, nil
}
func (q *Queue) save(entries []Entry) error {
	next := state{Version: 1, Scope: q.state.Scope, Entries: entries}
	if err := q.write(q.path, next); err != nil {
		return err
	}
	q.state = next
	return nil
}
func (q *Queue) Enqueue(message desktopnotify.Message) error {
	return q.EnqueueWithTrace(message, nil)
}

// Trace is frozen with the message so restart/rebind cannot change its origin.
func (q *Queue) EnqueueWithTrace(message desktopnotify.Message, trace *maintenance.WatchNotification) error {
	return q.enqueue(message, trace, "")
}

// EnqueueHeld keeps a fallback unsendable and unevictable until its source
// record has been durably removed. The revision identifies that source.
func (q *Queue) EnqueueHeld(message desktopnotify.Message, revision string) error {
	if revision == "" {
		return errors.New("desktop_handoff_revision_missing")
	}
	return q.enqueue(message, nil, revision)
}

func (q *Queue) enqueue(message desktopnotify.Message, trace *maintenance.WatchNotification, revision string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := desktopnotify.Validate(message); err != nil {
		return err
	}
	for _, entry := range q.state.Entries {
		if entry.Message.ID == message.ID {
			return nil
		}
	}
	entries := append([]Entry(nil), q.state.Entries...)
	// Retain recent receipts across restarts and rebindings, never evict pending work.
	if len(entries) >= maxEntries {
		for i, entry := range entries {
			if entry.Delivered && entry.HeldBy == "" {
				entries = append(entries[:i], entries[i+1:]...)
				break
			}
		}
		if len(entries) >= maxEntries {
			return ErrFull
		}
	}
	var frozen *maintenance.WatchNotification
	if trace != nil {
		copy := *trace
		frozen = &copy
	}
	entries = append(entries, Entry{Message: message, Created: time.Now().Unix(), Watch: frozen, HeldBy: revision, Delivered: revision != ""})
	return q.save(entries)
}

// ReleaseHandedOff also recovers a restart after source deletion but before
// release. IDs in the durable source snapshot remain held. Returns the
// candidate IDs even when saving fails, so callers can log the failed release.
func (q *Queue) ReleaseHandedOff(revision string, pending map[string]bool) ([]string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	var entries []Entry
	var released []string
	for i, entry := range q.state.Entries {
		if entry.HeldBy == "" || entry.HeldBy != revision || pending[entry.Message.ID] {
			continue
		}
		if entries == nil {
			entries = append([]Entry(nil), q.state.Entries...)
		}
		entries[i].HeldBy, entries[i].Delivered = "", false
		released = append(released, entry.Message.ID)
	}
	if entries == nil {
		return nil, nil
	}
	return released, q.save(entries)
}

// FirstPendingID checks the head of a notification class without touching retry state.
func (q *Queue) FirstPendingID(prefix string) string {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, entry := range q.state.Entries {
		if !entry.Delivered && strings.HasPrefix(entry.Message.ID, prefix) {
			return entry.Message.ID
		}
	}
	return ""
}

// Contains also checks retained receipts for delivered notifications.
func (q *Queue) Contains(id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, entry := range q.state.Entries {
		if entry.Message.ID == id {
			return true
		}
	}
	return false
}

func (q *Queue) Next(now time.Time) (Entry, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, entry := range q.state.Entries {
		if !entry.Delivered && entry.RetryAt <= now.Unix() {
			if entry.Watch != nil {
				copy := *entry.Watch
				entry.Watch = &copy
			}
			return entry, true
		}
	}
	return Entry{}, false
}

// BeginFallbackSubmission checkpoints uncertainty before calling the OS. A
// restart cannot tell whether that call ran, so Next leaves the entry silent.
func (q *Queue) BeginFallbackSubmission(id string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	entries := append([]Entry(nil), q.state.Entries...)
	for i := range entries {
		entry := &entries[i]
		if entry.Message.ID != id {
			continue
		}
		if entry.Delivered {
			return errors.New("desktop_fallback_not_pending")
		}
		// Older builds understand Delivered as a terminal fence.
		entry.Delivered, entry.SubmissionUncertain = true, true
		return q.save(entries)
	}
	return errors.New("desktop_message_missing")
}

func (q *Queue) Complete(id string, delivered bool, now time.Time) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	entries := append([]Entry(nil), q.state.Entries...)
	for i := range entries {
		if entries[i].Message.ID != id {
			continue
		}
		if entries[i].Delivered && !entries[i].SubmissionUncertain {
			return nil
		}
		entries[i].Delivered = delivered
		entries[i].SubmissionUncertain = false
		if !delivered {
			entries[i].Attempts++
			delay := time.Minute * time.Duration(1<<min(entries[i].Attempts-1, 4))
			entries[i].RetryAt = now.Add(delay).Unix()
		}
		return q.save(entries)
	}
	return errors.New("desktop_message_missing")
}
func (q *Queue) Counts() (pending, delivered int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, entry := range q.state.Entries {
		if entry.SubmissionUncertain {
			continue
		}
		if entry.Delivered && entry.HeldBy == "" {
			delivered++
		} else {
			pending++
		}
	}
	return
}
