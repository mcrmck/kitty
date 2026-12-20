// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kovidgoyal/go-parallel"
	"github.com/kovidgoyal/kitty/tools/cli"
	"github.com/kovidgoyal/kitty/tools/tty"
	"github.com/kovidgoyal/kitty/tools/utils/shlex"
)

var _ = fmt.Print

type options struct {
	Domain         string
	To             string
	Session        string
	Name           string
	Uid            string
	TakeOver       bool
	Rerun          bool
	KeepExitStatus bool
	Scrollback     int
	Owner          string
	// For run, empty for the default of the daemon
	WindowScrollback string
}

// The options of each command, GetOptionValues() wants a field for each option and only those
type domain_options struct{ Domain, To string }
type run_options struct {
	Domain, To, Session, Name, Uid, Scrollback, Owner string
	TakeOver, Rerun, KeepExitStatus                   bool
}
type attach_options struct {
	Domain, To, Uid, Owner   string
	TakeOver, KeepExitStatus bool
}

type kill_options struct {
	Domain, To, Uid, Owner string
}

type serve_options struct {
	Domain, ListenOn string
	Scrollback       int
}

// Connect to the daemon of the domain at the address to, see daemon_address(),
// starting it if it is not running
func connect(domain, to string, start bool) (net.Conn, error) {
	network, path, err := daemon_address(domain, to)
	if err != nil {
		return nil, err
	}
	conn, err := net.Dial(network, path)
	if err == nil || !start {
		return conn, err
	}
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, "daemon", "serve", "--domain", domain)
	if to != "" {
		cmd.Args = append(cmd.Args, "--listen-on", to)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Dir = "/"
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	go func() { _ = cmd.Wait() }()
	for range 100 {
		if conn, err = net.Dial(network, path); err == nil {
			return conn, nil
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil, fmt.Errorf("The daemon did not start: %w", err)
}

// Connect to the daemon, which must be running
func connect_to_running(domain, to string) (net.Conn, error) {
	conn, err := connect(domain, to, false)
	if err != nil && (errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED)) {
		if to != "" {
			return nil, fmt.Errorf("No daemon is running at %s", to)
		}
		return nil, fmt.Errorf("No daemon is running for the domain %q, its windows are gone if it was running, as when the computer restarted", domain)
	}
	return conn, err
}

// Connect and send the request, connecting again if the daemon closed the
// connection without a response, which it does when it is exiting
func connect_and_request(domain, to string, start bool, req request) (conn net.Conn, resp response, err error) {
	for i := 0; ; i++ {
		if start {
			conn, err = connect(domain, to, true)
		} else {
			conn, err = connect_to_running(domain, to)
		}
		if err != nil {
			return
		}
		resp, err = request_response(conn, req)
		if err == nil {
			return
		}
		_ = conn.Close()
		if resp.Error != "" || i > 20 || !(errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)) {
			return nil, resp, err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The modes a program can set in the terminal, reset: the alternate screen,
// mouse tracking, focus, paste and color scheme reports, keyboard modes and
// flags, the cursor, margins and the style. Origin mode is left alone,
// resetting it moves the cursor home, and with the margins reset it addresses
// the same cells.
const reset_terminal = "\x1b[?1049l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1006l\x1b[?1016l\x1b[?2004l\x1b[?2031l\x1b[?2048l" +
	"\x1b[?1l\x1b>\x1b[<99u\x1b[=0u\x1b[?25h\x1b[?7h\x1b[0 q\x1b7\x1b[r\x1b8\x1b[m"

func request_response(conn net.Conn, req request) (resp response, err error) {
	req.Version = protocol_version
	if err = write_json_frame(conn, frame_request, req); err != nil {
		return
	}
	kind, payload, err := read_frame(conn, nil)
	if err != nil {
		return
	}
	if kind != frame_request {
		return resp, fmt.Errorf("Unexpected frame from the daemon: %c", kind)
	}
	if err = json.Unmarshal(payload, &resp); err == nil && resp.Error != "" {
		err = errors.New(resp.Error)
	}
	return
}

func term_size(term *tty.Term) (s win_size) {
	if sz, err := term.GetSize(); err == nil {
		s = win_size{Columns: sz.Col, Lines: sz.Row, Width: sz.Xpixel, Height: sz.Ypixel}
	}
	return
}

// Relay between the terminal and a window of the daemon, until the program
// exits or another client attaches to it. Returns the exit status of the program.
func attach(opts *options, req request) (rc int, err error) {
	term, err := tty.OpenControllingTerm(tty.SetRaw)
	if err != nil {
		return 1, err
	}
	defer func() { _ = term.RestoreAndClose() }()
	// What the program set in the terminal stays set when the program is
	// detached from, or the daemon goes away, or the program crashed, and the
	// terminal is used for other things after
	msg := ""
	defer func() { _ = term.WriteAllString(reset_terminal + msg) }()
	req.Size, req.TakeOver, req.KeepExitStatus, req.Owner = term_size(term), opts.TakeOver, opts.KeepExitStatus, opts.Owner
	var typed []byte
	req.Terminal, typed = query_terminal(term)
	req.Terminal.Kitty = kitty_vars()
	conn, _, err := connect_and_request(opts.Domain, opts.To, req.Cmd == "run", req)
	if err != nil {
		return 1, err
	}
	defer func() { _ = conn.Close() }()
	if len(typed) > 0 {
		if err = write_frame(conn, frame_data, typed); err != nil {
			return 1, err
		}
	}
	winch := make(chan os.Signal, 1)
	signal.Notify(winch, unix.SIGWINCH)
	defer signal.Stop(winch)
	// a panic in these would leave the terminal in raw mode, see recover_to()
	go func() {
		defer recover_to(conn)
		for range winch {
			_ = write_frame(conn, frame_resize, term_size(term).encode())
		}
	}()
	go func() {
		defer recover_to(conn)
		buf := make([]byte, 64*1024)
		for {
			n, err := term.Read(buf)
			if n > 0 && write_frame(conn, frame_data, buf[:n]) != nil {
				return
			}
			if err != nil {
				return
			}
		}
	}()
	var buf []byte
	for {
		kind, payload, err := read_frame(conn, buf)
		if err != nil {
			if p := client_panic.Load(); p != nil {
				return 1, *p
			}
			// the daemon went away
			return 1, nil
		}
		buf = payload[:0]
		switch kind {
		case frame_data:
			if err = term.WriteAll(payload); err != nil {
				return 1, err
			}
		case frame_exit:
			_ = json.Unmarshal(payload, &rc)
			// the daemon keeps the exit status until the client has it
			_ = write_frame(conn, frame_exit, nil)
			return rc, nil
		case frame_detached:
			msg = "\r\n[detached: attached elsewhere]\r\n"
			return 0, nil
		}
	}
}

// The variables the daemon removes from the environment of its programs, as
// those of the kitty that started the program, which it outlives, see SetKittyEnv()
var kitty_var_names = []string{"KITTY_PID", "KITTY_WINDOW_ID", "KITTY_LISTEN_ON"}

func kitty_vars() (ans []string) {
	for _, k := range kitty_var_names {
		// fd: is an fd of the client
		if v := os.Getenv(k); v != "" && !strings.HasPrefix(v, "fd:") {
			ans = append(ans, k+"="+v)
		}
	}
	return
}

// In a kitten run by a program in a window of the daemon, set the KITTY_
// variables to those of the kitty attached to the window, as kittens such as
// ssh and @ need them, and they change each time the window is attached. Only
// in kittens that need them, as programs they run keep them, such as the shell
// run by the run-shell kitten.
func SetKittyEnv() {
	domain, session, id := os.Getenv("KITTY_DAEMON_DOMAIN"), os.Getenv("KITTY_DAEMON_SESSION"), os.Getenv("KITTY_DAEMON_WINDOW")
	if domain == "" || os.Getenv("KITTY_PID") != "" {
		return
	}
	window, err := strconv.Atoi(id)
	if err != nil {
		return
	}
	conn, err := connect(domain, "", false)
	if err != nil {
		return
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(time.Second))
	if resp, err := request_response(conn, request{Cmd: "kitty_env", Session: session, Window: window}); err == nil {
		for _, x := range resp.Env {
			if k, v, found := strings.Cut(x, "="); found && slices.Contains(kitty_var_names, k) {
				_ = os.Setenv(k, v)
			}
		}
	}
}

// The panic in a goroutine of the client, reported by attach()
var client_panic atomic.Pointer[error]

// Close the connection when a goroutine of the client panics, so that attach()
// returns, restores the terminal and reports it, rather than the client ending
// with the terminal in raw mode
func recover_to(conn net.Conn) {
	if r := recover(); r != nil {
		var err error = parallel.Format_stacktrace_on_panic(r, 1)
		client_panic.Store(&err)
		_ = conn.Close()
	}
}

func list(opts *options) (err error) {
	conn, err := connect_to_running(opts.Domain, opts.To)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	resp, err := request_response(conn, request{Cmd: "list"})
	if err != nil {
		return err
	}
	for _, s := range resp.Sessions {
		fmt.Println(s.Name)
		for _, w := range s.Windows {
			state := "detached"
			if w.Client {
				state = "attached"
			}
			if w.Exited != nil {
				fmt.Printf("  %s: %s (exited with %d)\n", w.Uid, strings.Join(w.Argv, " "), *w.Exited)
				continue
			}
			id := strconv.Itoa(w.Id)
			if w.Name != "" {
				id += " " + w.Name
			}
			fmt.Printf("  %s: %s (%dx%d, %s) %s\n", id, strings.Join(w.Argv, " "), w.Size.Columns, w.Size.Lines, state, w.Title)
		}
	}
	return
}

// A value for a line of a kitty session file, which expands $VARS once
func session_value(s string) string {
	return strings.ReplaceAll(s, "$", "$$")
}

// An argument of a launch line of a kitty session file
func session_arg(s string) string {
	if s == "" {
		return "''"
	}
	return session_value(shlex.Quote(s))
}

// A kitty session file that attaches to all the windows of the session, one per tab
func session_file(opts *options, name string) (err error) {
	conn, err := connect_to_running(opts.Domain, opts.To)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	resp, err := request_response(conn, request{Cmd: "list"})
	if err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	for _, s := range resp.Sessions {
		if s.Name != name {
			continue
		}
		for _, w := range s.Windows {
			if w.Exited != nil {
				continue
			}
			title := strings.Join(strings.Fields(w.Title), " ")
			fmt.Printf("new_tab %s\n", session_value(title))
			line := "launch --cwd " + session_arg(w.Cwd)
			var args []string
			if opts.To == "" {
				// kitty runs the window in the domain, see launch --domain
				line += " --domain " + session_arg(opts.Domain) + " --domain-uid " + session_arg(w.Uid)
				if w.Name != "" {
					// run again if it exited, the argv is as given to run, the
					// argv of windows kitty created has kitty's wrappers
					args = append([]string{"--"}, w.Argv...)
				}
			} else {
				args = []string{exe, "daemon"}
				// the windows of the session are wanted in this kitty, even when attached elsewhere
				common := []string{"--domain", opts.Domain, "--take-over", "--to", opts.To}
				if w.Name != "" {
					// running the program again if it exited, the session file keeps working
					args = append(append(append(args, "run"), common...), "--session", name, "--name", w.Name, "--")
					args = append(args, w.Argv...)
				} else {
					// not its number, which a new daemon uses again for another window
					args = append(append(append(args, "attach"), common...), "--uid", w.Uid)
				}
			}
			for _, a := range args {
				line += " " + session_arg(a)
			}
			fmt.Println(line)
		}
		return nil
	}
	return fmt.Errorf("No session named %q", name)
}

// The session and the window, by its number or its name
func window_args(cmd string, args []string) (req request, err error) {
	if len(args) != 2 {
		return req, errors.New("Give the name of the session and the number or name of the window")
	}
	req.Cmd, req.Session = cmd, args[0]
	if req.Window, err = strconv.Atoi(args[1]); err != nil {
		req.Name, err = args[1], nil
	}
	return
}

func EntryPoint(root *cli.Command) {
	var opts options
	parent := root.AddSubCommand(&cli.Command{
		Name:                 "daemon",
		ShortDescription:     "Keep programs running in sessions that survive kitty quitting, to attach to them again later",
		Usage:                "command [options] [args]",
		SubCommandIsOptional: false,
	})
	add_domain := func(sc *cli.Command) {
		sc.Add(cli.OptionSpec{Name: "--domain", Default: "default", Help: "The domain of the sessions, each has its own daemon"})
		if sc.Name != "serve" {
			sc.Add(cli.OptionSpec{Name: "--to", Help: "The address of the daemon, like those of :option:`kitty --listen-on`, only unix: for now. By default a socket of the domain that only you can access."})
		}
	}
	add_take_over := func(sc *cli.Command) {
		sc.Add(cli.OptionSpec{Name: "--take-over", Type: "bool-set", Help: "Attach even if the window is attached in another terminal, which is detached from it"})
		sc.Add(cli.OptionSpec{Name: "--keep-exit-status", Type: "bool-set", Help: "Keep the exit status of the window with the uid for ten minutes after this client got it, for the :code:`status` command and for attaching again. For a client whose connection to the terminal can be lost before the terminal gets the exit status, as over ssh. Without it the exit status is dropped once the client has it."})
		sc.Add(cli.OptionSpec{Name: "--owner", Help: "Who this client attaches for, such as a kitty window. Closing a kitty window ends its program with :code:`kitten daemon kill --owner`, which does nothing if another terminal took the window over since."})
	}
	get := func(cmd *cli.Command) error {
		var err error
		switch cmd.Name {
		case "run":
			var o run_options
			err = cmd.GetOptionValues(&o)
			opts.Domain, opts.To, opts.Session, opts.Name, opts.Uid = o.Domain, o.To, o.Session, o.Name, o.Uid
			opts.TakeOver, opts.Rerun, opts.KeepExitStatus, opts.WindowScrollback, opts.Owner = o.TakeOver, o.Rerun, o.KeepExitStatus, o.Scrollback, o.Owner
		case "attach":
			var o attach_options
			err = cmd.GetOptionValues(&o)
			opts.Domain, opts.To, opts.Uid, opts.TakeOver, opts.KeepExitStatus, opts.Owner = o.Domain, o.To, o.Uid, o.TakeOver, o.KeepExitStatus, o.Owner
		case "kill":
			var o kill_options
			err = cmd.GetOptionValues(&o)
			opts.Domain, opts.To, opts.Uid, opts.Owner = o.Domain, o.To, o.Uid, o.Owner
		case "serve":
			var o serve_options
			err = cmd.GetOptionValues(&o)
			opts.Domain, opts.To, opts.Scrollback = o.Domain, o.ListenOn, o.Scrollback
		default:
			var o domain_options
			err = cmd.GetOptionValues(&o)
			opts.Domain, opts.To = o.Domain, o.To
		}
		if err != nil {
			return err
		}
		return check_name("domain", opts.Domain)
	}
	sc := parent.AddSubCommand(&cli.Command{
		Name:             "run",
		ShortDescription: "Run a program in a session of the daemon and attach to it",
		Usage:            "[options] [program and its arguments, the shell by default]",
		Run: func(cmd *cli.Command, args []string) (int, error) {
			if err := get(cmd); err != nil {
				return 1, err
			}
			cwd, _ := os.Getwd()
			if opts.Rerun && opts.Uid == "" {
				return 1, errors.New("--rerun needs --uid")
			}
			req := request{Cmd: "run", Session: opts.Session, Name: opts.Name, Uid: opts.Uid, Argv: args, Cwd: cwd, Env: os.Environ(), Rerun: opts.Rerun}
			if opts.WindowScrollback != "" {
				n, err := strconv.ParseInt(opts.WindowScrollback, 10, 64)
				if err != nil {
					return 1, fmt.Errorf("The number of lines of scrollback is not a number: %s", opts.WindowScrollback)
				}
				// negative numbers are effectively infinite, as for scrollback_lines
				lines := uint(math.MaxUint32)
				if n >= 0 {
					lines = uint(min(n, math.MaxUint32))
				}
				req.Scrollback = &lines
			}
			return attach(&opts, req)
		},
	})
	add_domain(sc)
	add_take_over(sc)
	sc.Add(cli.OptionSpec{Name: "--session", Default: "main", Help: "The name of the session to run the program in"})
	sc.Add(cli.OptionSpec{Name: "--uid", Help: "A uid for the window, unique among those of all sessions. If there is a window with the uid, attach to it rather than running the program, so running again after the connection to the daemon was lost does not run the program twice."})
	sc.Add(cli.OptionSpec{Name: "--rerun", Type: "bool-set", Help: "If the window with the :option:`--uid` exited, run the program again rather than exiting with its exit status. Used by kitty to restore windows in a domain, see :option:`launch --domain`."})
	sc.Add(cli.OptionSpec{Name: "--scrollback", Help: "The number of lines of scrollback of the window, kept to show them on attaching, if a new window is created. Negative numbers are (effectively) infinite scrollback, as for :opt:`scrollback_lines`. By default, that of the daemon, see the :code:`--scrollback` option of :code:`kitten daemon serve`."})
	sc.Add(cli.OptionSpec{Name: "--name", Help: "A name for the window. If the session has a window with the name, attach to it rather than running the program. Then a kitty session file that runs programs in named windows attaches to them again when they are still running."})
	sc = parent.AddSubCommand(&cli.Command{
		Name:             "attach",
		ShortDescription: "Attach to a window of a session of the daemon",
		Usage:            "[options] [session window]",
		Run: func(cmd *cli.Command, args []string) (int, error) {
			if err := get(cmd); err != nil {
				return 1, err
			}
			req := request{Cmd: "attach", Uid: opts.Uid}
			if opts.Uid == "" {
				var err error
				if req, err = window_args("attach", args); err != nil {
					return 1, err
				}
			} else if len(args) > 0 {
				return 1, errors.New("Give either --uid or the session and window, not both")
			}
			return attach(&opts, req)
		},
	})
	add_domain(sc)
	add_take_over(sc)
	sc.Add(cli.OptionSpec{Name: "--uid", Help: "Attach to the window with this uid, in any session, rather than to the session and window given as arguments"})
	sc = parent.AddSubCommand(&cli.Command{
		Name:             "status",
		ShortDescription: "Whether the window with the uid is running, or exited, with its exit status. Fails if there is no such window.",
		Usage:            "[options] uid",
		Run: func(cmd *cli.Command, args []string) (int, error) {
			if err := get(cmd); err != nil {
				return 1, err
			}
			if len(args) != 1 {
				return 1, errors.New("Give the uid of the window")
			}
			conn, err := connect_to_running(opts.Domain, opts.To)
			if err != nil {
				return 1, err
			}
			defer func() { _ = conn.Close() }()
			resp, err := request_response(conn, request{Cmd: "status", Uid: args[0]})
			if err != nil {
				return 1, err
			}
			if resp.Exited != nil {
				fmt.Println("exited", *resp.Exited)
			} else {
				fmt.Println("running")
			}
			return 0, nil
		},
	})
	add_domain(sc)
	sc = parent.AddSubCommand(&cli.Command{
		Name:             "kill",
		ShortDescription: "Hang up the program in a window of a session of the daemon",
		Usage:            "[options] [session window]",
		Run: func(cmd *cli.Command, args []string) (int, error) {
			if err := get(cmd); err != nil {
				return 1, err
			}
			req := request{Cmd: "kill", Uid: opts.Uid}
			if opts.Uid == "" {
				var err error
				if req, err = window_args("kill", args); err != nil {
					return 1, err
				}
			} else if len(args) > 0 {
				return 1, errors.New("Give either --uid or the session and window, not both")
			}
			req.Owner = opts.Owner
			conn, err := connect_to_running(opts.Domain, opts.To)
			if err != nil {
				return 1, err
			}
			defer func() { _ = conn.Close() }()
			_, err = request_response(conn, req)
			return 0, err
		},
	})
	add_domain(sc)
	sc.Add(cli.OptionSpec{Name: "--uid", Help: "Hang up the program in the window with this uid, in any session, rather than in the session and window given as arguments, or forget its exit status if it exited"})
	sc.Add(cli.OptionSpec{Name: "--owner", Help: "Only if the client that attached to the window last had this :option:`kitten daemon run --owner`. Used by kitty when a window is closed."})
	sc = parent.AddSubCommand(&cli.Command{
		Name:             "list",
		ShortDescription: "List the sessions of the daemon and their windows",
		Run: func(cmd *cli.Command, args []string) (int, error) {
			if err := get(cmd); err != nil {
				return 1, err
			}
			return 0, list(&opts)
		},
	})
	add_domain(sc)
	sc = parent.AddSubCommand(&cli.Command{
		Name:             "session-file",
		ShortDescription: "Write a kitty session file that attaches to the windows of a session",
		Usage:            "[options] session",
		Run: func(cmd *cli.Command, args []string) (int, error) {
			if err := get(cmd); err != nil {
				return 1, err
			}
			if len(args) != 1 {
				return 1, errors.New("Give the name of the session")
			}
			return 0, session_file(&opts, args[0])
		},
	})
	add_domain(sc)
	sc = parent.AddSubCommand(&cli.Command{
		Name:             "serve",
		ShortDescription: "Run the daemon of a domain, which the other commands start when it is not running",
		Run: func(cmd *cli.Command, args []string) (int, error) {
			if err := get(cmd); err != nil {
				return 1, err
			}
			if opts.Scrollback < 0 {
				return 1, fmt.Errorf("The number of lines of scrollback cannot be negative: %d", opts.Scrollback)
			}
			if err := serve(opts.Domain, opts.To, uint(opts.Scrollback), nil); err != nil {
				return 1, err
			}
			return 0, nil
		},
	})
	add_domain(sc)
	sc.Add(cli.OptionSpec{Name: "--listen-on", Help: "The address to listen on, like those of :option:`kitty --listen-on`, only unix: for now. By default a socket of the domain that only you can access."})
	sc.Add(cli.OptionSpec{Name: "--scrollback", Default: "2000", Type: "int", Help: "The number of lines of scrollback of each window run without the :code:`--scrollback` option of :code:`kitten daemon run`, kept to show them on attaching. The default is the same as for :opt:`scrollback_lines`. Each line takes about 12 bytes for each column."})
}
