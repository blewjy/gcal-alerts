package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// StateTTL is how long a fired-notification record is kept. 48 hours is longer
// than the 24-hour event lookahead, so a record can never be missed by pruning.
const StateTTL = 48 * time.Hour

// StateKey builds the deduplication key for one reminder of one event
// occurrence.
//
// The start time is part of the key so a rescheduled (or recurring) meeting
// produces a fresh key and still notifies.
func StateKey(eventID string, startTime time.Time, offsetMinutes int) string {
	return fmt.Sprintf("%s|%s|%d", eventID, startTime.UTC().Format(time.RFC3339), offsetMinutes)
}

// State is the persistent deduplication ledger stored in state.json.
//
// It maps StateKey -> the RFC3339 timestamp at which the notification fired.
// All methods are safe for concurrent use.
type State struct {
	mu      sync.Mutex
	path    string
	entries map[string]string

	// now is the clock seam.
	now func() time.Time
	// write is the persistence seam.
	write func(path string, data []byte, perm os.FileMode) error
}

// NewState returns an empty ledger bound to path.
func NewState(path string) *State {
	return &State{
		path:    path,
		entries: map[string]string{},
		now:     time.Now,
		write:   atomicWrite,
	}
}

// LoadState loads the ledger, tolerating a missing or corrupt file (a corrupt
// ledger must never stop notifications; it only risks duplicate reminders).
func LoadState(path string) (*State, error) {
	return LoadStateWith(path, time.Now)
}

// LoadStateWith loads the ledger using an injected clock.
func LoadStateWith(path string, now func() time.Time) (*State, error) {
	s := NewState(path)
	if now != nil {
		s.now = now
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("read state %s: %w", path, err)
	}
	if len(data) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(data, &s.entries); err != nil {
		// Start fresh rather than blocking all notifications forever.
		s.entries = map[string]string{}
	}
	if s.entries == nil {
		s.entries = map[string]string{}
	}
	return s, nil
}

// Path returns the backing file path.
func (s *State) Path() string { return s.path }

// HasFired reports whether the given reminder already fired.
func (s *State) HasFired(eventID string, start time.Time, offsetMinutes int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.entries[StateKey(eventID, start, offsetMinutes)]
	return ok
}

// HasFiredKey reports whether key is present in the ledger.
func (s *State) HasFiredKey(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.entries[key]
	return ok
}

// MarkFired records a key as fired and persists the ledger.
func (s *State) MarkFired(eventID string, start time.Time, offsetMinutes int) error {
	return s.MarkFiredKeys([]string{StateKey(eventID, start, offsetMinutes)})
}

// MarkFiredKeys records several keys at once and persists a single time.
func (s *State) MarkFiredKeys(keys []string) error {
	if len(keys) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	stamp := s.now().UTC().Format(time.RFC3339)
	for _, key := range keys {
		// Keep the first-fired timestamp: coalescing re-marks earlier reminders
		// that already fired, and the ledger should record when they first did.
		if _, exists := s.entries[key]; exists {
			continue
		}
		s.entries[key] = stamp
	}
	return s.saveLocked()
}

// Prune drops entries older than StateTTL and returns the number removed.
func (s *State) Prune() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pruneLocked()
}

func (s *State) pruneLocked() int {
	cutoff := s.now().Add(-StateTTL)
	removed := 0
	for key, stamp := range s.entries {
		firedAt, err := time.Parse(time.RFC3339, stamp)
		if err != nil || firedAt.Before(cutoff) {
			delete(s.entries, key)
			removed++
		}
	}
	return removed
}

// Save prunes stale entries then writes the ledger with 0600 permissions.
func (s *State) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked()
}

func (s *State) saveLocked() error {
	s.pruneLocked()

	// Marshal in a stable key order so the file is diff-friendly.
	keys := make([]string, 0, len(s.entries))
	for k := range s.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	ordered := make(map[string]string, len(keys))
	for _, k := range keys {
		ordered[k] = s.entries[k]
	}

	data, err := json.MarshalIndent(ordered, "", "  ")
	if err != nil {
		return fmt.Errorf("encode state: %w", err)
	}
	data = append(data, '\n')
	if err := s.write(s.path, data, 0o600); err != nil {
		return fmt.Errorf("write state %s: %w", s.path, err)
	}
	return nil
}

// Keys returns a sorted snapshot of the ledger (tests and diagnostics).
func (s *State) Keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.entries))
	for k := range s.entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Len returns the number of recorded keys.
func (s *State) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// atomicWrite writes data to a temp file next to path and renames it into place.
func atomicWrite(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)

	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, perm); err != nil {
		return err
	}
	return os.Rename(name, path)
}
