//go:build !linux

package main

func platformDiskUsage(string) (total, free uint64, ok bool) { return 0, 0, false }
