package cli

// UsePromptTerminal makes the login's renewal prompt see a terminal (or not).
func UsePromptTerminal(tty bool) (restore func()) {
	prev := promptTerminal
	promptTerminal = func(*App) bool { return tty }
	return func() { promptTerminal = prev }
}
