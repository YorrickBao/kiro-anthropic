//go:build !darwin && !linux && !windows

package main

// kiroOSRelease is empty on platforms without a verified kernel-release
// source; the SDK user agents then carry the bare platform name.
func kiroOSRelease() string { return "" }
