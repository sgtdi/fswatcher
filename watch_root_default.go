//go:build !darwin || ios || !cgo

package fswatcher

func platformWatchRoot(path string) string { return path }
