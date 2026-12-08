//go:build darwin

package main

import "syscall"

// kiroOSRelease returns the kernel release, which is what Node's os.release()
// reports on macOS (for example 25.6.0).
func kiroOSRelease() string {
	release, err := syscall.Sysctl("kern.osrelease")
	if err != nil {
		return ""
	}
	return release
}
