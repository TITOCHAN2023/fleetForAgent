// Package receipts prevents duplicate execution across device restarts. A
// pending receipt has an unknown outcome and is never automatically rerun.
package receipts

import (
	"encoding/json"
	"errors"
	"github.com/TITOCHAN2023/fleetForAgent/internal/vault"
	"os"
	"sync"
	"time"
)

type Entry struct {
	Digest    string `json:"digest"`
	Expires   int64  `json:"expires"`
	Complete  bool   `json:"complete"`
	Retryable bool   `json:"retryable,omitempty"`
	// Finished orders eviction. Receipts written by older versions lack it.
	Finished int64 `json:"finished,omitempty"`
}
type Claim struct {
	Execute     bool
	Interrupted bool
	Reply       json.RawMessage
}
type Store struct {
	closed  bool
	mu      sync.Mutex
	objects *vault.Objects
	index   map[string]Entry
	spill   spill
}

func Open(dir string, c *vault.Cipher) (*Store, error) {
	objects, err := vault.OpenObjects(dir, c)
	if err != nil {
		return nil, err
	}
	s := &Store{objects: objects, index: map[string]Entry{}}
	b, err := objects.Read("index")
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err == nil && (json.Unmarshal(b, &s.index) != nil || s.index == nil) {
		return nil, errors.New("invalid invocation receipt index")
	}
	for id, e := range s.index {
		if len(id) > 4096 || len(e.Digest) != 64 || e.Expires <= 0 {
			return nil, errors.New("invalid invocation receipt")
		}
	}
	if err := s.spill.load(objects); err != nil {
		return nil, err
	}
	return s, nil
}
func (s *Store) save(index map[string]Entry) error {
	b, err := json.Marshal(index)
	if err != nil {
		return err
	}
	return s.objects.Write("index", b)
}
func (s *Store) Claim(id, digest string, expires time.Time) (Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(id) > 4096 || len(digest) != 64 {
		return Claim{}, errors.New("invalid invocation identity")
	}
	if s.closed {
		return Claim{}, errors.New("receipt store closed for handoff")
	}
	now := time.Now().UnixMilli()
	if e, ok := s.index[id]; ok && (!e.Complete || e.Expires >= now) {
		if e.Digest != digest {
			return Claim{}, errors.New("correlation reused with different input or caller")
		}
		if e.Retryable {
			e.Retryable, e.Complete, e.Finished = false, false, 0
			if err := s.put(id, e, now); err != nil {
				return Claim{}, err
			}
			return Claim{Execute: true}, nil
		}
		if !e.Complete {
			return Claim{Interrupted: true}, nil
		}
		b, err := s.objects.Read("reply/" + id)
		if err != nil {
			return Claim{}, err
		}
		return Claim{Reply: b}, nil
	}
	if e, ok := s.spill.pending[hashID(id)]; ok {
		if e.Digest != digest {
			return Claim{}, errors.New("correlation reused with different input or caller")
		}
		return Claim{Interrupted: true}, nil
	}
	if s.spill.isRetired(id, now) {
		return Claim{}, ErrReplyEvicted
	}
	// The durable intent is committed before any native program starts.
	if err := s.put(id, Entry{Digest: digest, Expires: expires.UnixMilli()}, now); err != nil {
		return Claim{}, err
	}
	return Claim{Execute: true}, nil
}

// put saves one entry, making room first. Spilled state is durable before the
// index drops it, so a crash at any point leaves at least one record of an id.
func (s *Store) put(id string, e Entry, now int64) error {
	next := make(map[string]Entry, len(s.index)+1)
	for key, old := range s.index {
		if key != id && (!old.Complete || old.Expires >= now) {
			next[key] = old
		}
	}
	if len(next) >= maxIndex {
		if err := s.spill.makeRoom(s.objects, next, now); err != nil {
			return err
		}
	}
	next[id] = e
	if err := s.save(next); err != nil {
		return err
	}
	old := s.index
	s.index = next
	for key, e := range old {
		if _, ok := next[key]; !ok && e.Complete {
			_ = s.objects.Remove("reply/" + key)
		}
	}
	return nil
}
func (s *Store) Complete(id string, reply json.RawMessage) error {
	return s.finish(id, reply, false)
}

// Defer records a response that proves no side effect occurred (for example,
// waiting for local consent). A retry is allowed only for the same digest.
func (s *Store) Defer(id string, reply json.RawMessage) error {
	return s.finish(id, reply, true)
}
func (s *Store) finish(id string, reply json.RawMessage, retryable bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("receipt store closed for handoff")
	}
	e, ok := s.index[id]
	spilled := false
	if !ok {
		e, ok = s.spill.pending[hashID(id)]
		spilled = ok
	}
	if !ok {
		return errors.New("missing invocation receipt")
	}
	if e.Complete {
		return nil
	}
	if err := s.objects.Write("reply/"+id, reply); err != nil {
		return err
	}
	now := time.Now().UnixMilli()
	e.Complete = true
	e.Retryable = retryable
	e.Finished = now
	if err := s.put(id, e, now); err != nil {
		return err
	}
	if spilled {
		s.spill.forgetPending(s.objects, id)
	}
	return nil
}
func (s *Store) EnableEncryption(c *vault.Cipher) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objects.EnableEncryption(c)
}
func (s *Store) Encrypted() bool { return s.objects.Encrypted() }

// Lookup is read-only and cannot turn an interrupted execution into new work.
func (s *Store) Lookup(id string) (Claim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.index[id]
	if !ok {
		e, ok = s.spill.pending[hashID(id)]
	}
	if !ok || e.Complete && e.Expires < time.Now().UnixMilli() {
		return Claim{}, os.ErrNotExist
	}
	if !e.Complete {
		return Claim{Interrupted: true}, nil
	}
	b, err := s.objects.Read("reply/" + id)
	if err != nil {
		return Claim{}, err
	}
	return Claim{Reply: b}, nil
}

func (s *Store) Close() { s.mu.Lock(); s.closed = true; s.mu.Unlock() }
