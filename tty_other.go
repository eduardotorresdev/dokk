//go:build !(darwin || linux || freebsd || netbsd || openbsd)

package main

import "os"

func ttyWidth(*os.File) int { return 0 }

func diskUsage(string) (total, used uint64) { return 0, 0 }
