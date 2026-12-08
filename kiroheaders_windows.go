//go:build windows

package main

import (
	"fmt"
	"syscall"
	"unsafe"
)

// rtlOSVersionInfo mirrors RTL_OSVERSIONINFOW.
type rtlOSVersionInfo struct {
	Size       uint32
	Major      uint32
	Minor      uint32
	Build      uint32
	Platform   uint32
	CSDVersion [128]uint16
}

// kiroOSRelease returns the OS version, which is what Node's os.release()
// reports on Windows (for example 10.0.22631).
func kiroOSRelease() string {
	var vi rtlOSVersionInfo
	vi.Size = uint32(unsafe.Sizeof(vi))
	status, _, _ := syscall.NewLazyDLL("ntdll.dll").NewProc("RtlGetVersion").Call(uintptr(unsafe.Pointer(&vi)))
	if status != 0 {
		return ""
	}
	return fmt.Sprintf("%d.%d.%d", vi.Major, vi.Minor, vi.Build)
}
