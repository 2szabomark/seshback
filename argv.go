package main

import (
	"os"
	"path/filepath"
	"strings"
)

// How many values a claude flag takes.
type arity int

const (
	none     arity = iota // --flag
	one                   // --flag <v>
	optional              // --flag [v]
	many                  // --flag <v...>
)

// What happens to a flag when a session is stored and replayed.
type policy int

const (
	drop     policy = iota // never stored (start-up action, prompt text, print-only)
	keep                   // stored and replayed
	pathOnly               // stored only when every value is an existing file (inline JSON may hold tokens)
	bypass                 // stored as the Bypass marker
	printing               // non-interactive run: the session is not registered at all
)

type flagSpec struct {
	arity  arity
	policy policy
}

// Allowlist. A flag that is not here is dropped and never written to disk.
var flagSpecs = map[string]flagSpec{
	"--add-dir":                            {many, keep},
	"--agent":                              {one, keep},
	"--allowedTools":                       {many, keep},
	"--allowed-tools":                      {many, keep},
	"--autocompact":                        {one, keep},
	"--ax-screen-reader":                   {none, keep},
	"--brief":                              {none, keep},
	"--chrome":                             {none, keep},
	"--no-chrome":                          {none, keep},
	"--disable-slash-commands":             {none, keep},
	"--disallowedTools":                    {many, keep},
	"--disallowed-tools":                   {many, keep},
	"--effort":                             {one, keep},
	"--fallback-model":                     {one, keep},
	"--ide":                                {none, keep},
	"--model":                              {one, keep},
	"--permission-mode":                    {one, keep},
	"--plugin-dir":                         {one, keep},
	"--remote-control":                     {optional, keep},
	"--rc":                                 {optional, keep},
	"--remote-control-session-name-prefix": {one, keep},
	"--restricted":                         {none, keep},
	"--setting-sources":                    {one, keep},
	"--strict-mcp-config":                  {none, keep},
	"--system-prompt-file":                 {one, keep},
	"--append-system-prompt-file":          {one, keep},
	"--tools":                              {many, keep},
	"--verbose":                            {none, keep},

	"--settings":   {one, pathOnly},
	"--mcp-config": {many, pathOnly},

	"--dangerously-skip-permissions":       {none, bypass},
	"--allow-dangerously-skip-permissions": {none, keep},

	"-p": {none, printing}, "--print": {none, printing},

	"--agents": {one, drop}, "--append-system-prompt": {one, drop}, "--system-prompt": {one, drop},
	"--allow-account-switch": {none, drop}, "--bg": {none, drop}, "--background": {none, drop},
	"--bare": {none, drop}, "--safe-mode": {none, drop}, "--betas": {many, drop},
	"--cloud": {optional, drop}, "-c": {none, drop}, "--continue": {none, drop},
	"-d": {optional, drop}, "--debug": {optional, drop}, "--debug-file": {one, drop},
	"--desktop": {none, drop}, "--environment": {one, drop},
	"--exclude-dynamic-system-prompt-sections": {none, drop}, "--file": {many, drop},
	"--fork-session": {none, drop}, "--from-pr": {optional, drop},
	"-n": {one, drop}, "--name": {one, drop}, "--plugin-url": {one, drop},
	"--prompt-suggestions": {optional, drop}, "-r": {optional, drop}, "--resume": {optional, drop},
	"--session-id": {one, drop}, "--system-prompt-snapshot": {one, drop},
	"--teleport": {optional, drop}, "--tmux": {none, drop}, "-w": {optional, drop}, "--worktree": {optional, drop},
}

// Dropped on purpose and replaced by --resume or restored by claude itself: not worth a warning.
var silentDrops = map[string]bool{
	"-c": true, "--continue": true, "-r": true, "--resume": true, "--session-id": true,
	"-n": true, "--name": true, "--fork-session": true, "-w": true, "--worktree": true,
	"--teleport": true, "--from-pr": true, "--tmux": true, "-d": true, "--debug": true, "--debug-file": true,
}

type filteredArgv struct {
	Args    []string // safe to store and replay
	Dropped []string // flag names only, never values
	Bypass  bool
	Remote  bool
	Print   bool
}

// filterArgv reduces the arguments of a claude process (without argv[0]) to what may be stored.
func filterArgv(args []string, cwd string) filteredArgv {
	var out filteredArgv
	for i := 0; i < len(args); {
		tok := args[i]
		i++
		if tok == "--" { // only prompt text follows
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			continue // initial prompt: the conversation already contains it
		}
		name, inline, hasInline := strings.Cut(tok, "=")
		spec, known := flagSpecs[name]
		if !known {
			out.Dropped = append(out.Dropped, name)
			// Its values are unknown as well; skipping to the next flag avoids storing them.
			for i < len(args) && !strings.HasPrefix(args[i], "-") {
				i++
			}
			continue
		}
		var vals []string
		if hasInline {
			vals = []string{inline}
		} else {
			switch spec.arity {
			case one:
				if i < len(args) {
					vals = append(vals, args[i])
					i++
				}
			case optional:
				if i < len(args) && !strings.HasPrefix(args[i], "-") {
					vals = append(vals, args[i])
					i++
				}
			case many:
				for i < len(args) && !strings.HasPrefix(args[i], "-") {
					vals = append(vals, args[i])
					i++
				}
			}
		}
		switch spec.policy {
		case printing:
			out.Print = true
		case bypass:
			out.Bypass = true
		case keep:
			if name == "--permission-mode" && len(vals) == 1 && vals[0] == "bypassPermissions" {
				out.Bypass = true
				continue
			}
			if name == "--remote-control" || name == "--rc" {
				out.Remote = true
				// The title comes back with the conversation; replaying it would undo a later rename.
				out.Args = append(out.Args, "--remote-control")
				continue
			}
			out.Args = append(append(out.Args, name), vals...)
		case pathOnly:
			ok := len(vals) > 0
			for _, v := range vals {
				p := v
				if !filepath.IsAbs(p) {
					p = filepath.Join(cwd, p)
				}
				if st, err := os.Stat(p); err != nil || st.IsDir() {
					ok = false
				}
			}
			if ok {
				out.Args = append(append(out.Args, name), vals...)
			} else {
				out.Dropped = append(out.Dropped, name)
			}
		case drop:
			if !silentDrops[name] {
				out.Dropped = append(out.Dropped, name)
			}
		}
	}
	return out
}

// claudeArgs returns the arguments after the claude executable, and whether argv is a claude process.
// It also accepts "node /path/to/claude ...".
func claudeArgs(argv []string) ([]string, bool) {
	for i := 0; i < len(argv) && i < 2; i++ {
		b := filepath.Base(argv[i])
		if b == "claude" || b == "claude.exe" ||
			(b == "cli.js" && strings.Contains(argv[i], "claude-code")) {
			return argv[i+1:], true
		}
		if i == 0 && b != "node" && b != "bun" {
			break
		}
	}
	return nil, false
}
