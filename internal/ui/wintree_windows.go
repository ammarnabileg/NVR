//go:build windows

package ui

import (
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"github.com/lxn/win"
)

var (
	user32        = syscall.NewLazyDLL("user32.dll")
	procEnumChild = user32.NewProc("EnumChildWindows")
	procGetClassW = user32.NewProc("GetClassNameW")
	procGetParent = user32.NewProc("GetParent")
	procIsVisible = user32.NewProc("IsWindowVisible")
)

// dumpWindowTree lists every child window (class, parent, visibility, rect,
// ex-style) so a blank-UI report can be diagnosed from the log alone.
func dumpWindowTree(root win.HWND) string {
	var b strings.Builder
	var rr win.RECT
	win.GetWindowRect(root, &rr)
	fmt.Fprintf(&b, "window tree root=%x rect=%v ex=%#x\n", root, rr, win.GetWindowLong(root, win.GWL_EXSTYLE))
	n := 0
	cb := syscall.NewCallback(func(h uintptr, _ uintptr) uintptr {
		n++
		if n > 400 {
			return 0
		}
		buf := make([]uint16, 64)
		procGetClassW.Call(h, uintptr(unsafe.Pointer(&buf[0])), 64)
		p, _, _ := procGetParent.Call(h)
		v, _, _ := procIsVisible.Call(h)
		var r win.RECT
		win.GetWindowRect(win.HWND(h), &r)
		fmt.Fprintf(&b, "  %x parent=%x vis=%d class=%s rect=(%d,%d)-(%d,%d) ex=%#x\n", h, p, v,
			syscall.UTF16ToString(buf), r.Left, r.Top, r.Right, r.Bottom, win.GetWindowLong(win.HWND(h), win.GWL_EXSTYLE))
		return 1
	})
	procEnumChild.Call(uintptr(root), cb, 0)
	return b.String()
}
