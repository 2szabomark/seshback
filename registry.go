package main

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const (
	up   = "up"
	down = "down"

	stIdle      = ""
	stStarting  = "starting"
	stRunning   = "running"
	stAttention = "needs-attention"
	stWaitCwd   = "waiting-cwd"
	stFailed    = "failed"
	stLost      = "lost"
	stLogin     = "blocked-login"
)

// Slot is one place where the user keeps a session. The session id may change (/clear), the slot stays.
type Slot struct {
	ID         string    `json:"id"`
	SessionID  string    `json:"session_id"`
	Previous   []string  `json:"previous_session_ids,omitempty"`
	Cwd        string    `json:"cwd"`
	ConfigDir  string    `json:"config_dir,omitempty"`
	Name       string    `json:"name,omitempty"`
	Argv       []string  `json:"argv,omitempty"`
	Dropped    []string  `json:"argv_dropped,omitempty"`
	Bypass     bool      `json:"bypass,omitempty"`
	Remote     bool      `json:"remote,omitempty"`
	Pinned     bool      `json:"pinned,omitempty"`
	Source     string    `json:"source"` // hook | scan | history
	Desired    string    `json:"desired"`
	EndReason  string    `json:"last_end_reason,omitempty"`
	Pid        int       `json:"pid,omitempty"`
	PidStarted string    `json:"pid_started,omitempty"`
	BootID     string    `json:"boot_id,omitempty"`
	Transcript string    `json:"transcript,omitempty"`
	HadHistory bool      `json:"had_history,omitempty"`
	State      string    `json:"state,omitempty"`
	Attempts   int       `json:"attempts,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	NextTry    time.Time `json:"next_try"`
	VanishedAt time.Time `json:"vanished_at"`
	FirstSeen  time.Time `json:"first_seen"`
	LastSeen   time.Time `json:"last_seen"`
}

type Registry struct {
	Schema      int              `json:"schema"`
	LingerSetBy bool             `json:"linger_enabled_by_us,omitempty"`
	Slots       map[string]*Slot `json:"slots"`
}

type Config struct {
	Restore    string   `json:"restore"`     // remote | pinned | all | off
	Bypass     bool     `json:"bypass"`      // give back --dangerously-skip-permissions
	ExcludeCwd []string `json:"exclude_cwd"` // glob patterns
}

func home() string { h, _ := os.UserHomeDir(); return h }

func xdg(env, def string) string {
	if v := os.Getenv(env); filepath.IsAbs(v) {
		return filepath.Join(v, "seshback")
	}
	return filepath.Join(home(), def, "seshback")
}
func stateDir() string  { return xdg("XDG_STATE_HOME", ".local/state") }
func configDir() string { return xdg("XDG_CONFIG_HOME", ".config") }
func dataDir() string   { return xdg("XDG_DATA_HOME", ".local/share") }

func loadConfig() (Config, error) {
	c := Config{Restore: "remote", Bypass: true}
	b, err := os.ReadFile(filepath.Join(configDir(), "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err == nil && !validRestore(c.Restore) {
		err = fmt.Errorf("restore must be remote, pinned, all or off, not %q", c.Restore)
	}
	if err != nil {
		return c, fmt.Errorf("config.json: %w", err)
	}
	return c, nil
}

func validRestore(s string) bool {
	return s == "remote" || s == "pinned" || s == "all" || s == "off"
}

func saveConfig(c Config) error {
	if c.ExcludeCwd == nil {
		c.ExcludeCwd = []string{}
	}
	return writeJSON(filepath.Join(configDir(), "config.json"), c)
}

func (c Config) excluded(cwd string) bool {
	for _, p := range c.ExcludeCwd {
		if ok, _ := filepath.Match(p, cwd); ok {
			return true
		}
		if base, found := strings.CutSuffix(p, "/*"); found && strings.HasPrefix(cwd, base+"/") {
			return true
		}
	}
	return false
}

// writeJSON replaces path atomically with mode 0600.
func writeJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-*") // CreateTemp uses 0600
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

var errLocked = errors.New("locked by another seshback process")

// lock takes an exclusive file lock, waiting at most wait.
func lock(name string, wait time.Duration) (func(), error) {
	if err := os.MkdirAll(stateDir(), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(stateDir(), name), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, err
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errLocked
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func registryPath() string { return filepath.Join(stateDir(), "registry.json") }

func readRegistry() (*Registry, error) {
	r := &Registry{Schema: 1, Slots: map[string]*Slot{}}
	b, err := os.ReadFile(registryPath())
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, r); err != nil {
		return nil, fmt.Errorf("registry.json is damaged: %w", err)
	}
	if r.Schema != 1 {
		return nil, fmt.Errorf("registry.json has schema %d, this version knows 1", r.Schema)
	}
	if r.Slots == nil {
		r.Slots = map[string]*Slot{}
	}
	return r, nil
}

// update runs fn on the registry under the lock and saves it when fn reports a change.
func update(wait time.Duration, fn func(*Registry) (bool, error)) error {
	unlock, err := lock("registry.lock", wait)
	if err != nil {
		return err
	}
	defer unlock()
	r, err := readRegistry()
	if err != nil {
		return err
	}
	changed, err := fn(r)
	if err != nil || !changed {
		return err
	}
	return writeJSON(registryPath(), r)
}

func (r *Registry) add(s *Slot) *Slot {
	const abc = "abcdefghjkmnpqrstuvwxyz23456789"
	for {
		b := make([]byte, 4)
		if _, err := rand.Read(b); err != nil {
			panic(err)
		}
		for i := range b {
			b[i] = abc[int(b[i])%len(abc)]
		}
		if _, taken := r.Slots[string(b)]; !taken {
			s.ID = string(b)
			r.Slots[s.ID] = s
			return s
		}
	}
}

func (r *Registry) byProcess(p Proc) *Slot {
	for _, s := range r.Slots {
		if s.Pid == p.Pid && s.PidStarted == p.Started && s.BootID == bootID() {
			return s
		}
	}
	return nil
}

func (r *Registry) bySession(id, configDir string) *Slot {
	for _, s := range r.Slots {
		if s.SessionID == id && s.ConfigDir == configDir {
			return s
		}
	}
	return nil
}

func (r *Registry) sorted() []*Slot {
	out := make([]*Slot, 0, len(r.Slots))
	for _, s := range r.Slots {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].LastSeen.Equal(out[j].LastSeen) {
			return out[i].LastSeen.After(out[j].LastSeen)
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// find resolves a slot id, a session id or a unique name.
func (r *Registry) find(q string) (*Slot, error) {
	if s := r.Slots[q]; s != nil {
		return s, nil
	}
	var hits []*Slot
	for _, s := range r.sorted() {
		if s.SessionID == q || s.Name == q {
			hits = append(hits, s)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return nil, fmt.Errorf("no session matches %q; see `seshback ls --all`", q)
	}
	return nil, fmt.Errorf("%q matches %d sessions, use the slot id from `seshback ls --all`", q, len(hits))
}

func (s *Slot) setSession(id, transcript string) {
	if s.SessionID != id {
		if s.SessionID != "" {
			s.Previous = append([]string{s.SessionID}, s.Previous...)
			if len(s.Previous) > 10 {
				s.Previous = s.Previous[:10]
			}
		}
		s.SessionID = id
		s.HadHistory = false
		s.Transcript = ""
	}
	if transcript != "" {
		s.Transcript = transcript
	}
}

func (s *Slot) alive() bool {
	if s.Pid == 0 || s.BootID != bootID() {
		return false
	}
	p, err := readProc(s.Pid)
	return err == nil && p.Started == s.PidStarted
}

func (s *Slot) wanted(c Config) bool {
	if s.Desired != up {
		return false
	}
	switch c.Restore {
	case "all":
		return true
	case "remote":
		return s.Remote || s.Pinned
	case "pinned":
		return s.Pinned
	}
	return false
}
