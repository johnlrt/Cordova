//go:build windows

package main

import "syscall"

func initConsoleUTF8() {
	k32 := syscall.NewLazyDLL("kernel32.dll")
	_, _, _ = k32.NewProc("SetConsoleOutputCP").Call(65001)
	_, _, _ = k32.NewProc("SetConsoleCP").Call(65001)
}
