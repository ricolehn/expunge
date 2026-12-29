// Expunge asks data brokers to delete people's data. This program is the
// website with everything behind it, and the commands for whoever runs it.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/ricolehn/expunge/internal/brokers"
	"github.com/ricolehn/expunge/internal/config"
	"github.com/ricolehn/expunge/internal/store"
)

// version is set when a release is built.
var version = "dev"

const usage = `Usage: expunge <command>

  serve                         run the website (this is the default)
  check                         test the settings, Delistd and the mail account
  status                        show the runs, the queue and the limits
  resume                        end a pause in sending early

  admin reset                   choose a new password for the dashboard

  token create --label "Alice"  make a personal link for somebody
  token list                    show everybody with their link
  token revoke <token id>       make a link stop working. A run goes on
  token replace <token id>      make a new link for the same person

  run export <run id>           print everything stored about a person as JSON
  run cancel <run id>           stop sending requests and reading answers
  run delete <run id>           delete everything about a person

  healthcheck                   for Docker: does the website answer?
  version
`

func main() {
	syscall.Umask(0o077) // the data is nobody else's business, also Delistd's files
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop) // a second signal ends the program at once
	p := program{in: os.Stdin, out: os.Stdout, log: os.Stderr, env: os.Getenv}
	if err := p.run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "expunge:", err)
		os.Exit(1)
	}
}

type program struct {
	in       io.Reader
	out, log io.Writer
	env      func(string) string
}

// command is one of the operator's commands, with the settings and the
// database.
type command func(ctx context.Context, c *config.Config, s *store.Store, args []string) error

func (p program) run(ctx context.Context, args []string) error {
	name, rest := "serve", args
	if len(args) > 0 {
		name, rest = args[0], args[1:]
	}
	if (name == "token" || name == "run" || name == "admin") && len(rest) > 0 {
		name, rest = name+" "+rest[0], rest[1:]
	}
	switch name {
	case "help", "-h", "--help":
		_, err := io.WriteString(p.out, usage)
		return err
	case "version", "--version":
		_, err := fmt.Fprintf(p.out, "expunge %s, with the companies of Delistd %s\n", version, brokers.Version())
		return err
	}

	commands := map[string]command{
		"status": p.status, "resume": p.resume, "admin reset": p.adminReset,
		"token create": p.tokenCreate, "token list": p.tokenList, "token revoke": p.tokenRevoke, "token replace": p.tokenReplace,
		"run export": p.runExport, "run cancel": p.runCancel, "run delete": p.runDelete,
	}
	do, known := commands[name]
	if !known && name != "serve" && name != "check" && name != "healthcheck" {
		return fmt.Errorf("there is no command %q\n\n%s", name, usage)
	}
	c, err := config.Load(p.env)
	if err != nil {
		return fmt.Errorf("some settings are missing or wrong. They belong in the .env file or in the settings of the container:\n%w", err)
	}
	switch name {
	case "serve":
		return p.serve(ctx, c)
	case "check":
		return p.check(ctx, c)
	case "healthcheck":
		return healthcheck(ctx, c)
	}
	s, err := store.Open(c.Database(), c.Secret)
	if err != nil {
		return fmt.Errorf("can't open the database %s: %w", c.Database(), err)
	}
	defer func() { _ = s.Close() }()
	return do(ctx, c, s, rest)
}

// one returns the single argument of a command.
func one(args []string, what string) (string, error) {
	if len(args) != 1 || strings.HasPrefix(args[0], "-") {
		return "", errors.New("this command needs one " + what + ". See: expunge help")
	}
	return args[0], nil
}
