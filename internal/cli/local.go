package cli

import (
	"bento/internal/client"
)

// The rest of this file is what local mode shares with the ordinary commands.

// Server returns the Bento server a person is signed in to. address "" is the
// one of the last login.
func (a *App) Server(address string) (string, *client.Client, error) {
	server, token, err := a.connection(address)
	if err != nil {
		return "", nil, err
	}
	return server, client.New(server, token), nil
}

func (a *App) Say(format string, args ...any)  { a.say(format, args...) }
func (a *App) Warn(format string, args ...any) { a.warn(format, args...) }
func (a *App) PrintJSON(v any)                 { a.printJSON(v) }

func (a *App) Table(head []string, rows [][]string) { a.table(head, rows) }

// ReadSecret asks for a value without showing it, or reads standard input.
func (a *App) ReadSecret(prompt string) (string, error) { return a.readSecret(prompt) }

// Ask prints a question and returns the line that answers it.
func (a *App) Ask(question string) (string, error) { return a.ask(question) }

// Exit ends a command with a code when everything is printed already.
func Exit(code int) error { return exitError(code) }

// ErrUsage ends a command whose command line was wrong, and explained as such.
var ErrUsage = errUsage
