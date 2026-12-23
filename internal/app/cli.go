package app

// The command line of rmx-server: run the server, the Docker healthcheck,
// and the user commands.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/rmx-lt/rmx-server-app/internal/auth"
	"github.com/rmx-lt/rmx-server-app/internal/config"
	"github.com/rmx-lt/rmx-server-app/internal/db"
)

const usage = `usage:
  rmx-server                      run the server (settings from the environment)
  rmx-server healthcheck          exit 0 if GET /health answers 200
  rmx-server create-user <name>   add a login; the password is read from stdin
  rmx-server set-password <name>  new password from stdin; logs the user out everywhere
  rmx-server delete-user <name>   remove a login and all its sessions
  rmx-server create-upload-token <name>  print a new token that can only upload firmware and
                                         update a mower;
                                         an older one of that name ends
  rmx-server delete-upload-token <name>  end a token

The user and token commands need only DATABASE_URL. On the VPS, for example:
  docker compose exec -T app /app/rmx-server create-user admin < password-file
On a terminal the password is asked twice and not shown.`

// Main runs the command line with args (without the program name) and
// returns the exit code.
func Main(args []string) int {
	// Local development: read .env if there is one. In a container all
	// settings come from the environment and there is no .env file.
	config.LoadDotenv(".env")

	switch {
	case len(args) == 0:
		return runServer()
	// For the Docker HEALTHCHECK, since the runtime image has no shell or curl.
	case len(args) == 1 && args[0] == "healthcheck":
		return healthcheck()
	case len(args) == 2 && slices.Contains([]string{"create-user", "set-password", "delete-user", "create-upload-token", "delete-upload-token"}, args[0]):
		return userCommand(args[0], args[1])
	case len(args) == 1 && (args[0] == "help" || args[0] == "--help" || args[0] == "-h"):
		fmt.Fprintln(os.Stderr, usage)
		return 0
	default:
		fmt.Fprintln(os.Stderr, usage)
		return 2
	}
}

func setupLogging() {
	var level slog.Level
	if err := level.UnmarshalText([]byte(os.Getenv("LOG_LEVEL"))); err != nil {
		level = slog.LevelInfo
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
}

func runServer() int {
	setupLogging()
	cfg, err := config.FromEnv()
	if err != nil {
		slog.Error("invalid settings", "error", err)
		return 1
	}
	ln, err := net.Listen("tcp", cfg.BindAddr)
	if err != nil {
		slog.Error("cannot listen", "error", err)
		return 1
	}
	// Ctrl+C, or SIGTERM (what `docker stop` sends).
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		slog.Info("shutdown requested")
	}()
	if err := Run(ctx, cfg, ln); err != nil {
		slog.Error(err.Error())
		return 1
	}
	return 0
}

// userCommand runs the user and token commands: there is no
// sign-up page, so logins are managed here, on the server, by whoever can run
// commands in the container. The password comes from stdin, never from the
// command line (which would end up in the shell history and the process list).
func userCommand(cmd, name string) int {
	err := func() error {
		password := ""
		if cmd == "create-user" || cmd == "set-password" {
			var err error
			if password, err = readNewPassword(); err != nil {
				return err
			}
		}
		databaseURL := os.Getenv("DATABASE_URL")
		if databaseURL == "" {
			return errors.New("DATABASE_URL is not set")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		// Migrations run here too, so the tables exist.
		pool, err := db.Connect(ctx, databaseURL, 1)
		if err != nil {
			return err
		}
		defer pool.Close()
		if err := db.Migrate(ctx, pool); err != nil {
			return err
		}
		switch cmd {
		case "create-user":
			return auth.CreateUser(ctx, pool, name, password)
		case "set-password":
			return auth.SetPassword(ctx, pool, name, password)
		case "create-upload-token":
			token, err := auth.CreateUploadToken(ctx, pool, name)
			if err == nil {
				fmt.Println(string(token)) // the only time it is shown
			}
			return err
		case "delete-upload-token":
			return auth.DeleteUploadToken(ctx, pool, name)
		default:
			return auth.DeleteUser(ctx, pool, name)
		}
	}()
	if err != nil {
		fmt.Fprintf(os.Stderr, "%s %s: %v\n", cmd, name, err)
		return 1
	}
	fmt.Fprintf(os.Stderr, "%s %s: done\n", cmd, name)
	return 0
}

// readNewPassword asks twice without echo on a terminal. Otherwise it reads
// the first line of stdin.
func readNewPassword() (string, error) {
	var password string
	if fd := int(os.Stdin.Fd()); term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, "New password: ")
		first, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		fmt.Fprint(os.Stderr, "Again: ")
		again, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return "", err
		}
		if string(first) != string(again) {
			return "", errors.New("the passwords don't match")
		}
		password = string(first)
	} else {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && line == "" {
			return "", errors.New("no password on stdin")
		}
		password = strings.TrimRight(line, "\r\n")
	}
	if err := auth.CheckPassword(password); err != nil {
		return "", err
	}
	return password, nil
}

// healthcheck does GET /health on our own port; the exit code is 0 only on HTTP 200.
func healthcheck() int {
	port := uint16(8080)
	if addr, err := netip.ParseAddrPort(os.Getenv("BIND_ADDR")); err == nil {
		port = addr.Port()
	}
	client := http.Client{Timeout: 3 * time.Second}
	res, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		return 1
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
