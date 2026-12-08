//go:build linux

package main

import "syscall"

// kiroOSRelease returns the kernel release, which is what Node's os.release()
// reports on Linux (for example 6.8.0-51-generic).
func kiroOSRelease() string {
	var uts syscall.Utsname
	if err := syscall.Uname(&uts); err != nil {
		return ""
	}
	release := make([]byte, 0, len(uts.Release))
	for _, c := range uts.Release {
		if c == 0 {
			break
		}
		release = append(release, byte(c))
	}
	return string(release)
}
