// Copyright 2026 Marcelo Cantos
// SPDX-License-Identifier: Apache-2.0

// Package reservations tracks exclusive-use holds on devices so
// parallel dev sessions don't yank each other's device state.
//
// A reservation is a {device, owner, expires_at, note} tuple. Only
// the owner can release or renew. Other mutating operations against
// the same device fail with a Conflict while the reservation is live.
// Read-only operations are unaffected.
//
// Device identity is normalized through a caller-supplied Normalizer
// (typically the inventory alias) so reserving "iPad" also blocks
// operations against iPad's raw UDID and vice versa.
package reservations

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/marcelocantos/spyder/internal/devicelane"
)

// DefaultTTL is the TTL applied when a caller passes 0.
const DefaultTTL = time.Hour

// MaxTTL is the soft cap applied to Acquire/Renew.
const MaxTTL = 24 * time.Hour

// Reservation describes a live device hold.
type Reservation struct {
	Device    string    `json:"device"` // canonical form (alias if known)
	Owner     string    `json:"owner"`
	ExpiresAt time.Time `json:"expires_at"`
	Note      string    `json:"note,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	// AllowSleep lets the holder put the device to sleep: spyder does
	// not restore its stay-awake setting while this lease lasts, and
	// restores it when the lease ends (🎯T318).
	AllowSleep bool `json:"allow_sleep,omitempty"`
	// Gen changes on every acquisition and renewal. A caller that took a
	// lease on someone's behalf releases exactly that lease with
	// ReleaseExact, never a renewal made since.
	Gen uint64 `json:"gen,omitempty"`
	// EndedOwner, EndedSince and EndedGen, on a settling hold, name the
	// lease whose end it is cleaning up after. EndedSince is that lease's
	// CreatedAt.
	EndedOwner string    `json:"ended_owner,omitempty"`
	EndedSince time.Time `json:"ended_since,omitzero"`
	EndedGen   uint64    `json:"ended_gen,omitempty"`
}

// SettlingOwner holds a device between one lease ending and the next
// starting, while spyder cleans up after the last holder (stops the apps
// it launched, restores stay-awake). It is not a person or an agent.
const SettlingOwner = "spyder:settling"

// IsSettling reports whether r is a settling hold.
func (r Reservation) IsSettling() bool { return r.Owner == SettlingOwner }

// Normalizer maps a user-supplied device reference (alias or raw UUID)
// to a canonical form used as the reservation key.
type Normalizer func(ref string) string

// Store is a concurrent-safe reservation book with file-backed
// persistence.
type Store struct {
	onChange func(string, Reservation)
	// observers are extra lifecycle observers (AddOnChange).
	observers []func(string, Reservation)
	mu        sync.Mutex
	path      string
	now       func() time.Time
	norm      Normalizer
	state     map[string]Reservation // canonical device → reservation
	// readOnly keeps the file as it was found (WithoutPersistence).
	readOnly bool
	// hostHold, while live, refuses every device (HoldHost).
	hostHold *Reservation
	// queue orders waiters; Acquire refuses a caller that would jump it.
	queue *Queue
	// gen numbers acquisitions and renewals (Reservation.Gen).
	gen uint64
	// settleTTL, when set, turns a lease that ends into a settling hold
	// of at most this long; Settled ends it. Zero hands over at once.
	settleTTL time.Duration
}

// Option configures a Store at construction.
type Option func(*Store)

// SetOnChange installs a synchronous lifecycle observer. It runs under the
// store lock and must not re-enter the store or perform network I/O.
func (s *Store) SetOnChange(fn func(string, Reservation)) {
	s.mu.Lock()
	s.onChange = fn
	s.mu.Unlock()
}

// AddOnChange installs a further lifecycle observer beside the one
// SetOnChange installs, under the same rules: it runs under the store
// lock and must not re-enter the store or perform I/O.
func (s *Store) AddOnChange(fn func(string, Reservation)) {
	s.mu.Lock()
	s.observers = append(s.observers, fn)
	s.mu.Unlock()
}

func (s *Store) changedLocked(kind string, r Reservation) {
	if s.onChange != nil {
		s.onChange(kind, r)
	}
	for _, fn := range s.observers {
		fn(kind, r)
	}
}

// WithoutPersistence makes the store read its file once, at start, and
// never write it. It is for a daemon that is not the writer of its data
// directory: it sees the leases that were there when it started and
// keeps its own in memory, and cannot overwrite the writer's file.
func WithoutPersistence() Option { return func(s *Store) { s.readOnly = true } }

// WithNow injects a clock. Defaults to time.Now.
func WithNow(now func() time.Time) Option { return func(s *Store) { s.now = now } }

// WithNormalizer injects a device-name normalizer. Defaults to identity.
func WithNormalizer(n Normalizer) Option { return func(s *Store) { s.norm = n } }

// New opens (or creates) a Store backed by the given file path.
// Passing an empty path makes the store in-memory only — useful for
// tests. Expired entries in the file are pruned on load.
func New(path string, opts ...Option) (*Store, error) {
	s := &Store{
		path:  path,
		now:   time.Now,
		norm:  func(ref string) string { return ref },
		state: map[string]Reservation{},
	}
	for _, o := range opts {
		o(s)
	}
	s.queue = NewQueue(func() time.Time { return s.now() })
	if path != "" {
		if err := s.load(); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("load reservations: %w", err)
		}
	}
	// Admission and the automation supervisor share this key, so a tick
	// on a UDID and an acquire of its alias take the same lane.
	devicelane.SetCanonical(s.norm)
	return s, nil
}

// Conflict is returned when a caller tries to acquire, modify, or act
// against a device that's already reserved by someone else, or that
// earlier callers are queued for.
type Conflict struct {
	Reservation Reservation
	// Queued is set when the device is free but Waiting callers queued
	// for it first; Head is the first of them.
	Queued  bool
	Device  string
	Waiting int
	Head    string
}

// Error implements error. Text includes the holder, expiry, and note
// for human-friendly resolution.
func (c *Conflict) Error() string {
	if c.Queued {
		return fmt.Sprintf("device %s is promised to the reservation queue: %d waiting ahead of you (first: %s)", c.Device, c.Waiting, c.Head)
	}
	if c.Reservation.IsSettling() {
		return fmt.Sprintf("device %s is settling: spyder is cleaning up after its last holder (%s), until %s at the latest",
			c.Reservation.Device, c.Reservation.Note, c.Reservation.ExpiresAt.Format(time.RFC3339))
	}
	msg := fmt.Sprintf("device %s is reserved by %s until %s",
		c.Reservation.Device, c.Reservation.Owner,
		c.Reservation.ExpiresAt.Format(time.RFC3339))
	if c.Reservation.Note != "" {
		msg += fmt.Sprintf(" (note: %q)", c.Reservation.Note)
	}
	return msg
}

// IsConflict reports whether err is a reservation Conflict.
func IsConflict(err error) bool {
	var c *Conflict
	return errors.As(err, &c)
}

// Acquire places a new reservation on device. Returns a Conflict if
// the device is already held by someone else, is settling after its last
// holder, or earlier callers are queued for it. If the caller is the
// existing holder, the existing reservation is renewed with the new
// TTL/note.
//
// Every path that takes a device (reserve, the queue's grants, pending
// actions, standing orders) comes through here, so the queue's order
// holds for all of them.
func (s *Store) Acquire(device, owner string, ttl time.Duration, note string) (Reservation, error) {
	return s.AcquireWith(device, owner, ttl, note, false)
}

// AcquireWith is Acquire with the lease's allow-sleep flag.
func (s *Store) AcquireWith(device, owner string, ttl time.Duration, note string, allowSleep bool) (Reservation, error) {
	if owner == "" {
		return Reservation{}, errors.New("owner is required")
	}
	if owner == SettlingOwner {
		return Reservation{}, errors.New("owner " + SettlingOwner + " is reserved for spyder")
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if ttl > MaxTTL {
		ttl = MaxTTL
	}

	// Normalise before the lane: the normaliser consults the inventory,
	// which may touch the filesystem (🎯T168). The lane is taken before
	// the store lock, and never the other way around.
	key := s.canonical(device)
	var reserved Reservation
	var err error
	devicelane.With(key, func() {
		reserved, err = s.acquireKey(key, owner, ttl, note, allowSleep)
	})
	return reserved, err
}

func (s *Store) acquireKey(key, owner string, ttl time.Duration, note string, allowSleep bool) (Reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.hostHoldLocked(key); err != nil {
		return Reservation{}, err
	}
	now := s.now()
	existing, held := s.liveLocked(key)
	if held {
		if existing.Owner != owner {
			return Reservation{}, &Conflict{Reservation: existing}
		}
		// Same owner — upgrade note + expiry.
		existing.ExpiresAt = now.Add(ttl)
		if note != "" {
			existing.Note = note
		}
		existing.AllowSleep = allowSleep
		s.gen++
		existing.Gen = s.gen
		s.state[key] = existing
		_ = s.saveLocked()
		s.changedLocked("renewed", existing)
		slog.Info("reservation renewed (acquire by same owner)",
			"device", key, "owner", owner, "ttl", ttl)
		return existing, nil
	}
	if head, n := s.queue.ahead(key, owner); n > 0 {
		return Reservation{}, &Conflict{Queued: true, Device: key, Waiting: n, Head: head}
	}
	s.gen++
	r := Reservation{
		Device:     key,
		Owner:      owner,
		ExpiresAt:  now.Add(ttl),
		Note:       note,
		CreatedAt:  now,
		AllowSleep: allowSleep,
		Gen:        s.gen,
	}
	s.state[key] = r
	_ = s.saveLocked()
	s.changedLocked("acquired", r)
	slog.Info("reservation acquired",
		"device", key, "owner", owner, "ttl", ttl, "note", note)
	return r, nil
}

// Queue returns the store's reservation queue.
func (s *Store) Queue() *Queue { return s.queue }

// EnableSettling makes a lease that ends (released or expired) pass
// through a settling hold of at most ttl, until Settled. The caller that
// enables it must call Settled after cleaning up.
func (s *Store) EnableSettling(ttl time.Duration) {
	s.mu.Lock()
	s.settleTTL = ttl
	s.mu.Unlock()
}

// Settled ends device's settling hold numbered gen, handing the device
// to whoever is next. It is a no-op when the device is not settling, or
// is settling after a different lease (that hold has its own cleanup).
func (s *Store) Settled(device string, gen uint64) {
	key := s.canonical(device)
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.state[key]
	if !ok || !r.IsSettling() || r.Gen != gen {
		return
	}
	delete(s.state, key)
	_ = s.saveLocked()
	s.changedLocked("settled", r)
	slog.Info("reservation settled", "device", key, "after", s.now().Sub(r.CreatedAt).Round(time.Millisecond))
}

// liveLocked returns key's live reservation, ending it first when it has
// expired (a settling hold in its place when settling is on).
func (s *Store) liveLocked(key string) (Reservation, bool) {
	r, ok := s.state[key]
	if !ok {
		return Reservation{}, false
	}
	if !s.now().After(r.ExpiresAt) {
		return r, true
	}
	s.endLocked(key, r, "expired")
	r, ok = s.state[key]
	return r, ok
}

// endLocked ends lease r on key: it becomes a settling hold when
// settling is on, or is removed. An expired settling hold is removed
// (cleanup ran out of time; hand over anyway).
func (s *Store) endLocked(key string, r Reservation, kind string) {
	now := s.now()
	switch {
	case r.IsSettling():
		delete(s.state, key)
		s.changedLocked("settled", r)
		slog.Warn("reservation settling timed out; handing over", "device", key)
	case s.settleTTL > 0:
		s.gen++
		s.state[key] = Reservation{
			Device:     key,
			Owner:      SettlingOwner,
			ExpiresAt:  now.Add(s.settleTTL),
			Note:       kind + " by " + r.Owner,
			CreatedAt:  now,
			Gen:        s.gen,
			EndedOwner: r.Owner,
			EndedSince: r.CreatedAt,
			EndedGen:   r.Gen,
		}
		s.changedLocked(kind, r)
	default:
		delete(s.state, key)
		s.changedLocked(kind, r)
	}
	_ = s.saveLocked()
}

// Release frees a reservation. Only the holder may release (or any
// caller if the reservation has already expired). Releasing a free
// device is a no-op (returns nil).
func (s *Store) Release(device, owner string) error {
	// Normalise before locking: the normaliser consults the inventory,
	// which may touch the filesystem (🎯T168).
	key := s.canonical(device)
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.state[key]
	if !ok {
		return nil
	}
	if s.now().After(existing.ExpiresAt) {
		s.endLocked(key, existing, "expired")
		slog.Info("reservation released (already expired)",
			"device", key, "prev_owner", existing.Owner)
		return nil
	}
	if existing.Owner != owner {
		if existing.IsSettling() {
			return nil // already released; spyder is cleaning up
		}
		return &Conflict{Reservation: existing}
	}
	s.endLocked(key, existing, "released")
	slog.Info("reservation released", "device", key, "owner", owner)
	return nil
}

// ReleaseExact releases owner's lease on device only if it is still the
// lease numbered gen: a claim the queue took for a waiter is given back,
// but a renewal the owner made since is left alone. It reports whether
// it released anything.
func (s *Store) ReleaseExact(device, owner string, gen uint64) bool {
	key := s.canonical(device)
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.liveLocked(key)
	if !ok || existing.Owner != owner || existing.Gen != gen {
		return false
	}
	s.endLocked(key, existing, "released")
	slog.Info("reservation released (exact)", "device", key, "owner", owner, "gen", gen)
	return true
}

// Renew extends the TTL on an existing reservation. Only the owner
// may renew. Returns a Conflict if another owner holds it.
func (s *Store) Renew(device, owner string, ttl time.Duration) (Reservation, error) {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	if ttl > MaxTTL {
		ttl = MaxTTL
	}

	// Normalise before locking: the normaliser consults the inventory,
	// which may touch the filesystem (🎯T168).
	key := s.canonical(device)
	s.mu.Lock()
	defer s.mu.Unlock()
	existing, ok := s.liveLocked(key)
	if !ok || existing.IsSettling() {
		return Reservation{}, fmt.Errorf("no active reservation on %s", key)
	}
	if existing.Owner != owner {
		return Reservation{}, &Conflict{Reservation: existing}
	}
	existing.ExpiresAt = s.now().Add(ttl)
	s.gen++
	existing.Gen = s.gen
	s.state[key] = existing
	_ = s.saveLocked()
	s.changedLocked("renewed", existing)
	slog.Info("reservation renewed",
		"device", key, "owner", owner, "ttl", ttl)
	return existing, nil
}

// Authorize returns nil if the device is free, the owner matches the
// current holder, or the current holder's reservation has expired.
// Otherwise returns a *Conflict. Callers pass "" for owner to
// represent an anonymous caller (rejected if anyone holds it).
func (s *Store) Authorize(device, owner string) error {
	// Normalise before locking: the normaliser consults the inventory,
	// which may touch the filesystem (🎯T168).
	key := s.canonical(device)
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.hostHoldLocked(key); err != nil {
		return err
	}
	existing, ok := s.liveLocked(key)
	if !ok || existing.Owner == owner {
		return nil
	}
	return &Conflict{Reservation: existing}
}

// List returns active (unexpired) reservations. Filters out expired
// entries as a side effect; persists the pruned state.
func (s *Store) List() []Reservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

// Get returns the active reservation for a device, if any.
func (s *Store) Get(device string) (Reservation, bool) {
	key := s.canonical(device) // before locking (🎯T168)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveLocked(key)
}

func (s *Store) canonical(ref string) string {
	if s.norm == nil {
		return ref
	}
	if n := s.norm(ref); n != "" {
		return n
	}
	return ref
}

func (s *Store) listLocked() []Reservation {
	out := make([]Reservation, 0, len(s.state))
	for k := range s.state {
		if r, ok := s.liveLocked(k); ok {
			out = append(out, r)
		}
	}
	return out
}

func (s *Store) load() error {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}
	var entries []Reservation
	if err := json.Unmarshal(data, &entries); err != nil {
		return fmt.Errorf("parsing reservations: %w", err)
	}
	now := s.now()
	for _, r := range entries {
		if now.Before(r.ExpiresAt) {
			s.state[r.Device] = r
		}
		s.gen = max(s.gen, r.Gen)
	}
	return nil
}

func (s *Store) saveLocked() error {
	if s.path == "" || s.readOnly {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	entries := make([]Reservation, 0, len(s.state))
	for _, r := range s.state {
		entries = append(entries, r)
	}
	data, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return err
	}
	// Atomic write: tmp + rename so a concurrent reader never sees a
	// half-written file. Both the daemon and `spyder run` may be
	// writing; atomic-rename keeps each individual write coherent
	// even if one is the eventual loser of a race.
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
