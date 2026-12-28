package service

// Windows cannot bind an ordinary open file to CreateProcess.
func PinLauncher(_ string) *Executable { return nil }
