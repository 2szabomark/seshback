package main

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"time"
)

type hookInput struct {
	SessionID  string `json:"session_id"`
	Transcript string `json:"transcript_path"`
	Cwd        string `json:"cwd"`
	Event      string `json:"hook_event_name"`
	Source     string `json:"source"`
	Reason     string `json:"reason"`
	Title      string `json:"session_title"`
	AgentID    string `json:"agent_id"`
}

// runHook records a SessionStart or SessionEnd. It must be fast and never write to stdout:
// SessionStart output would end up in the model's context.
func runHook(in io.Reader) error {
	var h hookInput
	if err := json.NewDecoder(io.LimitReader(in, 1<<20)).Decode(&h); err != nil {
		return err
	}
	if h.SessionID == "" || h.AgentID != "" {
		return nil
	}
	p, nested, err := owningClaude(os.Getppid())
	if err != nil {
		return err
	}
	if nested {
		return nil // started by another claude, e.g. from its Bash tool
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	return update(time.Second, func(r *Registry) (bool, error) {
		return applyHook(r, cfg, h, p, os.Getenv("CLAUDE_CONFIG_DIR"), time.Now()), nil
	})
}

func applyHook(r *Registry, cfg Config, h hookInput, p Proc, configDir string, now time.Time) bool {
	slot := r.byProcess(p)
	if h.Event == "SessionEnd" {
		if slot == nil { // not ours, or a newer process has taken over the conversation
			return false
		}
		slot.LastSeen = now
		slot.EndReason = h.Reason
		// A closed terminal, SIGTERM and a shutdown all report "other": keep those wanted.
		if h.Reason == "prompt_input_exit" || h.Reason == "logout" {
			slot.Desired = down
			slot.State = stIdle
		}
		return true
	}
	if h.Event != "SessionStart" {
		return false
	}
	args, _ := claudeArgs(p.Argv)
	f := filterArgv(args, h.Cwd)
	if f.Print || (slot == nil && cfg.excluded(h.Cwd)) {
		return false
	}
	sameProcess := slot != nil
	if slot == nil {
		slot = r.bySession(h.SessionID, configDir)
	}
	if slot == nil {
		slot = r.add(&Slot{Cwd: h.Cwd, ConfigDir: configDir, FirstSeen: now})
	}
	if !sameProcess {
		ours := slot.State == stStarting || slot.State == stAttention
		if !ours { // our own start replays what is stored, minus what the config withholds
			slot.Argv, slot.Dropped, slot.Bypass = f.Args, f.Dropped, f.Bypass
		}
		// Once remote, always remote: --resume reconnects by itself without the flag.
		slot.Remote = slot.Remote || f.Remote
		slot.Pid, slot.PidStarted, slot.BootID = p.Pid, p.Started, bootID()
		if slot.StartedAt.IsZero() || !ours {
			slot.StartedAt = now
			slot.Attempts = 0
		}
	}
	slot.setSession(h.SessionID, h.Transcript)
	if h.Title != "" {
		slot.Name = h.Title
	}
	slot.Source, slot.Desired, slot.State, slot.EndReason = "hook", up, stRunning, ""
	slot.LastSeen, slot.VanishedAt = now, time.Time{}
	return true
}

// owningClaude walks up from pid to the nearest claude process and tells whether
// that process itself runs inside another claude.
func owningClaude(pid int) (Proc, bool, error) {
	var found *Proc
	for depth := 0; pid > 1 && depth < 40; depth++ {
		p, err := readProc(pid)
		if err != nil {
			if found != nil {
				break
			}
			return Proc{}, false, err
		}
		if _, ok := claudeArgs(p.Argv); ok {
			if found != nil {
				return *found, true, nil
			}
			found = &p
		}
		pid = p.Parent
	}
	if found == nil {
		return Proc{}, false, errors.New("no claude process above the hook")
	}
	return *found, false, nil
}
