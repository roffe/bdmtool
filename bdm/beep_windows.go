package bdm

import "syscall"

var procBeep = syscall.NewLazyDLL("kernel32.dll").NewProc("Beep")

func playTone(t tone) { _, _, _ = procBeep.Call(uintptr(t.hz), uintptr(t.ms)) }
