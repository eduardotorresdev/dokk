//go:build windows

package swarm

import "os/exec"

// O servidor só roda em Linux; no Windows existe só a CLI remota.
func ownGroup(*exec.Cmd) {}

func Flock(string) (func(), error) { return func() {}, nil }

func killMarked(string) int { return 0 }
