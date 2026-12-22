package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
)

type remoteFile struct {
	Filename string `json:"filename"`
	Size     int64  `json:"size"`
}

type offer struct {
	Username string       `json:"username"`
	Title    string       `json:"title"`
	Files    []remoteFile `json:"files"`
	Paths    []string     `json:"paths,omitempty"`
	Created  int64        `json:"created"`
	// The peer's upload slot and queue when it answered; only used to sort results, never saved.
	free  bool
	queue int64
}

type record struct {
	Offer     offer         `json:"offer"`
	OfferID   string        `json:"offer_id"`
	Category  string        `json:"category"`
	Created   int64         `json:"created"`
	Removed   bool          `json:"removed,omitempty"`
	Removing  bool          `json:"removing,omitempty"`
	Sent      bool          `json:"sent,omitempty"`
	Completed bool          `json:"completed,omitempty"`
	Batches   []batchRecord `json:"batches,omitempty"`
	// Unreachable stops retrying an album whose peer stayed offline; a new add tries it again.
	Unreachable bool `json:"unreachable,omitempty"`
	// Retries counts how often the plugin queued the album's failed files again.
	Retries int `json:"retries,omitempty"`
	// Queued is when the last retry started; the wait for an offline peer counts from it.
	Queued int64 `json:"queued,omitempty"`
}

type batchRecord struct {
	ID          string       `json:"id"`
	Destination string       `json:"destination"`
	Files       []remoteFile `json:"files"`
}

type state struct {
	Offers map[string]offer  `json:"offers"`
	Jobs   map[string]record `json:"jobs"`
}

type store struct {
	mu    sync.Mutex
	path  string
	state state
}

func openStore(dir string) (*store, error) {
	if dir == "" {
		return nil, errors.New("HolyArrs did not provide a plugin data directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	s := &store{path: filepath.Join(dir, "state.json"), state: state{Offers: map[string]offer{}, Jobs: map[string]record{}}}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &s.state); err != nil || s.state.Offers == nil || s.state.Jobs == nil {
		return nil, errors.New("plugin state is invalid; restore state.json from backup before starting")
	}
	// Versions before 0.2.8 kept removed albums.
	maps.DeleteFunc(s.state.Jobs, func(_ string, r record) bool { return r.Removed })
	return s, nil
}

// save is called with mu held. Persist before publishing or enqueueing anything.
func (s *store) save(next state) error {
	b, err := json.Marshal(next)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(s.path), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), s.path); err != nil {
		return err
	}
	s.state = next
	dir, err := os.Open(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (s *store) copy() state { return state{maps.Clone(s.state.Offers), maps.Clone(s.state.Jobs)} }

// current returns the saved state. Its maps are replaced on every save, never changed, so reading them is safe.
func (s *store) current() state {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

// saveJob persists one download record, or deletes it once removed; called with the job locked (see lockJob) and mu free.
func (s *store) saveJob(id string, r record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.copy()
	if r.Removed {
		delete(next.Jobs, id)
	} else {
		next.Jobs[id] = r
	}
	return s.save(next)
}

func offerID(o offer) string {
	b, _ := json.Marshal(struct {
		Username string
		Files    []remoteFile
	}{o.Username, o.Files})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func uuid() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	b[6] = b[6]&15 | 64
	b[8] = b[8]&63 | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
