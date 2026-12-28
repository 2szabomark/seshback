//go:build !linux

package main

import "errors"

const platformSupported = false

type Proc struct {
	Pid, Parent int
	Started     string
	Argv        []string
}

func readProc(int) (Proc, error) { return Proc{}, errors.New("not supported on this system yet") }
func procCwd(int) string         { return "" }
func bootID() string             { return "" }
