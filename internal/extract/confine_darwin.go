package extract

// setDataLimit does nothing on macOS, which enforces no memory rlimit.
func setDataLimit() {}
