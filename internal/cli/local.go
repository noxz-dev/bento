package cli

import "bento/internal/client"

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
