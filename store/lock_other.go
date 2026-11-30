//go:build !unix

package store

// shortcut: sem flock fora do unix; só o busy_timeout do SQLite, como antes.
func lockWrite(string) (func(), error) { return func() {}, nil }
