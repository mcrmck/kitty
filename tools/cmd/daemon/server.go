// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package daemon

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/kovidgoyal/go-parallel"
	"github.com/kovidgoyal/go-shm/v3"
	"github.com/kovidgoyal/kitty/tools/tty"
	"github.com/kovidgoyal/kitty/tools/vt"
)

var _ = fmt.Print

// A daemon owns the programs of the sessions of a domain, in ptys. Each pty
// has a vt.Screen that is given all the output of its program, so that a
// client that attaches can be brought up to date.
type daemon struct {
	domain     string
	scrollback uint
	mu         sync.Mutex
	sessions   map[string]*session
	next_id    int
	// Held while running a program in a named window, so that there is one window with a name
	run_mu sync.Mutex
	logger *log.Logger
	// Closed when the daemon has no windows left, after it had some, and no
	// connection is being handled that could run one
	empty chan struct{}
	// Guarded by mu: the connections being handled, whether the daemon had
	// windows and whether it is exiting, after empty was closed
	handling             int
	had_windows, exiting bool
	// Guarded by mu: the windows run with a uid given by the client that
	// exited, by uid, so that a client that reconnects gets their exit status
	// rather than running the program again, see request.Uid. Kept until they
	// expire, or are killed.
	exited map[string]*exited_window
}

type exited_window struct {
	session, name, owner string
	argv                 []string
	status               int
	expires              time.Time
}

// How long the exit status of a window is kept for a client that never comes
// back, and after a client that asked for it acknowledged it: over ssh the
// acknowledgement comes from the client on the host, the connection to the
// terminal can be lost before it gets there, see request.KeepExitStatus
var keep_exited_for, keep_acknowledged_for = 7 * 24 * time.Hour, 10 * time.Minute

// How often expired exit statuses are dropped
var expire_every = time.Minute

// Close empty if the daemon is done, called with mu held. The exit statuses
// kept keep it running, so with clients over ssh it ends up to
// keep_acknowledged_for after its last window exited, rather than at once.
func (d *daemon) check_empty() {
	if d.had_windows && !d.exiting && len(d.sessions) == 0 && len(d.exited) == 0 && d.handling == 0 {
		d.exiting = true
		close(d.empty)
	}
}

// Log a message to the log of the daemon, which has no terminal
func (d *daemon) log(format string, args ...any) {
	if d.logger != nil {
		d.logger.Printf(format, args...)
	}
}

// Run f, logging a panic rather than letting it end the daemon and with it
// all the programs it runs. Returns false if f panicked.
func (d *daemon) safely(what string, f func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			d.log("Panic while %s: %s", what, parallel.Format_stacktrace_on_panic(r, 1))
			ok = false
		}
	}()
	f()
	return true
}

type session struct {
	name    string
	windows []*window
}

// A client writes from the goroutine reading its connection and from the loop of its window
type client struct {
	conn net.Conn
	mu   sync.Mutex
	// The frames for the attached client, written by write_frames() so that the
	// window loop parses the output while it is sent
	frames chan frame
	// Closed when write_frames() stopped, after an error
	dead chan struct{}
	// Whether the client is the one attached to its window, its input is
	// for the program only then
	attached atomic.Bool
	// Whether the loop of the window is waiting for the client to read
	blocking atomic.Bool
	// Whether the connection is left open after the last frame, for the
	// client to acknowledge the exit of the program, see read_client()
	wait_for_ack atomic.Bool
	// See request.KeepExitStatus
	keep_exit_status bool
	// See request.Owner
	owner string
}

// How long a client has to acknowledge the exit of the program
const ack_timeout = 10 * time.Second

// The most frames waiting to be sent to a client, the program then waits for
// the client, as for a terminal
const max_queued_frames = 64

// How long a request waits for the loop of a window, after which the client
// that holds it up, by not reading, is taken to be frozen and is disconnected
const frozen_client_timeout = 2 * time.Second

// The most data in a frame, more is sent in several frames
const max_data_frame_size = 1024 * 1024

type frame struct {
	kind    byte
	payload []byte
}

func (c *client) send(kind byte, payload []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return write_frame(c.conn, kind, payload)
}

// Start sending frames with queue(), in the order they are queued
func (c *client) start_frames() {
	c.frames, c.dead = make(chan frame, max_queued_frames), make(chan struct{})
	go func() {
		defer close(c.dead)
		for f := range c.frames {
			for first := true; first || len(f.payload) > 0; first = false {
				chunk := f.payload[:min(len(f.payload), max_data_frame_size)]
				f.payload = f.payload[len(chunk):]
				if c.send(f.kind, chunk) != nil {
					// The connection is left open, for read_client() to
					// read what the client sent before it went away, it
					// then detaches the client, which closes it
					return
				}
			}
		}
		if c.wait_for_ack.Load() {
			_ = c.conn.SetReadDeadline(time.Now().Add(ack_timeout))
		} else {
			_ = c.conn.Close()
		}
	}()
}

// Send the frame after those queued before, returns false if the client is gone
func (c *client) queue(kind byte, payload []byte) bool {
	select {
	case c.frames <- frame{kind, payload}:
		return true
	default:
	}
	// the window waits for the client, see run_in_loop()
	c.blocking.Store(true)
	defer c.blocking.Store(false)
	select {
	case c.frames <- frame{kind, payload}:
		return true
	case <-c.dead:
		return false
	}
}

// Send the frames that are queued and then close the connection, or close it
// at once if the client is gone
func (c *client) finish(at_once bool) {
	c.attached.Store(false)
	close(c.frames)
	if at_once {
		_ = c.conn.Close()
	}
}

type window struct {
	id  int
	uid string
	// Whether the uid was given by the client
	uid_given bool
	// Set when a client killed it, then its exit status is not kept
	killed atomic.Bool
	// The owner of the client that attached last, see request.Owner
	owner   atomic.Pointer[string]
	name    string
	session *session
	argv    []string
	cwd     string
	master  *os.File
	cmd     *exec.Cmd
	screen  *vt.Screen
	parser  *vt.Parser
	size    win_size
	// The replies of the terminal of the last client, for queries while no
	// client is attached, see screen_host
	da1, color_scheme string
	caps              terminal_caps
	// The KITTY_ variables of the kitty of the attached client
	kitty_env []string
	// Functions run by the loop of the window, which owns its state
	ops chan func()
	// Bytes for the program
	input chan []byte
	// Closed when the loop of the window ends
	done   chan struct{}
	client *client
	// The attached client, for other goroutines
	current     atomic.Pointer[client]
	title, icon string
	title_stack []string
	// Set when parsing the output panicked, the screen is then no longer
	// parsed or used for catch up, as its state is unknown
	broken bool
	// Whether the output being handled was sent to the client
	forwarded bool
}

// Gets the title and icon from the screen, which leaves them to its host
type screen_host struct {
	*vt.Screen
	w *window
}

// DA1 is answered by the terminal, kitty answers it in Python
func (h *screen_host) ReportDeviceAttributes(which uint, start_modifier byte) {
	if which == 0 && start_modifier == 0 {
		_, _ = h.Output.Write([]byte("\x1b[" + h.w.da1))
		return
	}
	h.Screen.ReportDeviceAttributes(which, start_modifier)
}

// The color scheme preference is answered by the terminal, kitty answers it in Python
func (h *screen_host) ReportDeviceStatus(which uint, private bool) {
	if which == 996 && private {
		if h.w.color_scheme != "" {
			_, _ = h.Output.Write([]byte("\x1b[" + h.w.color_scheme))
		}
		return
	}
	h.Screen.ReportDeviceStatus(which, private)
}

// XTGETTCAP is answered by the terminal, from its terminfo, with the replies
// it gave to the same queries, see terminal_caps
func (h *screen_host) RequestCapabilities(kind byte, query []byte) {
	if kind != '+' {
		h.Screen.RequestCapabilities(kind, query)
		return
	}
	for name := range bytes.SplitSeq(query, []byte{';'}) {
		_, _ = h.Output.Write([]byte("\x1bP" + h.w.caps.reply(string(name)) + "\x1b\\"))
	}
}

func (h *screen_host) SetTitle(title []byte) { h.w.title = string(title) }

// The most titles kept by the title stack
const max_title_stack = 256

// CSI 22 t and CSI 23 t, push and pop the title, as kitty does in Python,
// which ignores the icon
func (h *screen_host) ManipulateTitleStack(op uint, which uint) {
	if which != 0 && which != 2 {
		return
	}
	w := h.w
	switch {
	case op == 23 && len(w.title_stack) > 0:
		w.title = w.title_stack[len(w.title_stack)-1]
		w.title_stack = w.title_stack[:len(w.title_stack)-1]
	case op == 22 && w.title != "":
		if len(w.title_stack) >= max_title_stack {
			w.title_stack = w.title_stack[1:]
		}
		w.title_stack = append(w.title_stack, w.title)
	}
}
func (h *screen_host) SetIcon(icon []byte) { h.w.icon = string(icon) }

// The replies of the screen to queries go to the program while no client is
// attached, otherwise the terminal of the client answers them
type reply_writer struct{ w *window }

func (r reply_writer) Write(p []byte) (int, error) {
	if r.w.client == nil {
		select {
		case r.w.input <- bytes.Clone(p):
		default:
			// the program does not read its input, its replies are
			// dropped, rather than holding up the window
		}
	}
	return len(p), nil
}

// Run f in the loop of the window and wait for it, false if the loop has
// ended. A client that holds up the loop for too long, by not reading what is
// sent to it, is disconnected, so that another can take over the window.
func (w *window) owner_name() string {
	if o := w.owner.Load(); o != nil {
		return *o
	}
	return ""
}

// Whether the loop of the window ended, after its program exited
func (w *window) has_ended() bool {
	select {
	case <-w.done:
		return true
	default:
		return false
	}
}

func (w *window) run_in_loop(f func()) bool {
	finished := make(chan struct{})
	op := func() { defer close(finished); f() }
	timeout := time.NewTimer(frozen_client_timeout)
	defer timeout.Stop()
	for {
		select {
		case w.ops <- op:
			<-finished
			return true
		case <-w.done:
			return false
		case <-timeout.C:
			if c := w.current.Load(); c != nil && c.blocking.Load() {
				_ = c.conn.Close()
			}
			timeout.Reset(frozen_client_timeout)
		}
	}
}

// Run a program in a new window. before_start is called before the loop of
// the window starts, so that a client is attached before the program can exit.
func (d *daemon) new_window(sess_name string, req *request, before_start func(*window)) (w *window, err error) {
	argv := req.Argv
	if len(argv) == 0 {
		shell := os.Getenv("SHELL")
		if shell == "" {
			shell = "/bin/sh"
		}
		argv = []string{shell}
	}
	size := req.Size
	if size.Columns == 0 || size.Lines == 0 {
		size = win_size{Columns: 80, Lines: 24}
	}
	scrollback := d.scrollback
	if req.Scrollback != nil {
		scrollback = *req.Scrollback
	}
	screen, err := vt.NewScreen(uint(size.Columns), uint(size.Lines), scrollback)
	if err != nil {
		return nil, err
	}
	master_fd, slave, err := tty.OpenPty()
	if err != nil {
		return nil, err
	}
	master := os.NewFile(uintptr(master_fd), "pty-master")
	defer func() {
		if err != nil {
			_ = master.Close()
		}
	}()
	defer func() { _ = slave.Close() }()
	if err = unix.IoctlSetWinsize(master_fd, unix.TIOCSWINSZ, &unix.Winsize{Row: size.Lines, Col: size.Columns, Xpixel: size.Width, Ypixel: size.Height}); err != nil {
		return nil, err
	}
	d.mu.Lock()
	d.next_id++
	id := d.next_id
	d.mu.Unlock()
	env := slices.DeleteFunc(slices.Clone(req.Env), func(x string) bool {
		// these are those of the kitty that started the program, which it can outlive
		k, _, _ := strings.Cut(x, "=")
		return slices.Contains(kitty_var_names, k) || strings.HasPrefix(k, "KITTY_DAEMON_")
	})
	env = append(env, "KITTY_DAEMON_DOMAIN="+d.domain, "KITTY_DAEMON_SESSION="+sess_name, fmt.Sprintf("KITTY_DAEMON_WINDOW=%d", id))
	exe, err := look_path(argv[0], env, req.Cwd)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Env, cmd.Dir = env, req.Cwd
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	w = &window{
		id: id, argv: argv, cwd: req.Cwd, master: master, cmd: cmd, screen: screen, size: size,
		ops: make(chan func()), input: make(chan []byte, 256), done: make(chan struct{}), da1: "?62;c",
	}
	w.set_cell_size()
	screen.Output = reply_writer{w}
	// The terminal of an attached client removes the temporary files and
	// shared memory of images, which the screen reads first, see output()
	screen.ImageFilePolicy.DeleteTempFile = func(path string) {
		if w.client == nil && strings.Contains(path, "tty-graphics-protocol") && strings.HasPrefix(path, os.TempDir()) {
			_ = os.Remove(path)
		}
	}
	screen.ImageFilePolicy.UnlinkSharedMemory = func(name string) {
		if w.client == nil {
			_ = shm.ShmUnlink(name)
		}
	}
	w.parser = vt.NewParser(&screen_host{Screen: screen, w: w})
	// what the program was in the middle of writing goes to a client after the state
	w.parser.KeepUnfinished = true
	d.mu.Lock()
	sess := d.sessions[sess_name]
	if sess == nil {
		sess = &session{name: sess_name}
		d.sessions[sess_name] = sess
	}
	w.session, w.name, w.uid, w.uid_given = sess, req.Name, req.Uid, req.Uid != ""
	if w.uid == "" {
		w.uid = rand.Text()
	}
	sess.windows = append(sess.windows, w)
	d.had_windows = true
	d.mu.Unlock()
	before_start(w)
	go w.write_input()
	go d.run_window(w)
	return w, nil
}

// The executable for name, found with the PATH of the environment of the
// client, rather than that of the daemon, and relative to the working
// directory of the client
func look_path(name string, env []string, cwd string) (string, error) {
	if strings.Contains(name, "/") {
		if !filepath.IsAbs(name) && cwd != "" {
			return filepath.Join(cwd, name), nil
		}
		return name, nil
	}
	path, found := "", false
	for _, x := range env {
		if p, ok := strings.CutPrefix(x, "PATH="); ok {
			path, found = p, true
		}
	}
	if !found {
		path = os.Getenv("PATH")
	}
	for _, dir := range filepath.SplitList(path) {
		if dir == "" {
			dir = "."
		}
		if !filepath.IsAbs(dir) && cwd != "" {
			dir = filepath.Join(cwd, dir)
		}
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && st.Mode().IsRegular() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: not found in the PATH of the client", name)
}

// Change the cell size of the screen to that of the terminal of the client, which rescales the placements of images like
// a change of font size does. A terminal that does not report its size in pixels keeps the cell size it had.
func (w *window) set_cell_size() {
	if w.size.Columns == 0 || w.size.Lines == 0 || w.size.Width == 0 || w.size.Height == 0 {
		return
	}
	width, height := uint(w.size.Width/w.size.Columns), uint(w.size.Height/w.size.Lines)
	if width != w.screen.CellWidth || height != w.screen.CellHeight {
		w.screen.SetCellSize(width, height)
	}
}

// Write the input for the program to the pty until the loop of the window
// ends. The input channel is never closed, its senders select on done.
func (w *window) write_input() {
	for {
		var b []byte
		select {
		case b = <-w.input:
		case <-w.done:
			return
		}
		for len(b) > 0 {
			n, err := w.master.Write(b)
			if err != nil {
				if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
					continue
				}
				// the program exited, drop the input until done is closed
				b = nil
				break
			}
			b = b[n:]
		}
	}
}

func (w *window) resize(size win_size) {
	if size.Columns == 0 || size.Lines == 0 || size == w.size {
		return
	}
	grid_changed := size.Columns != w.size.Columns || size.Lines != w.size.Lines
	w.size = size
	w.set_cell_size()
	// as kitty, which does not resize the screen when only the cell size
	// changed, a resize resets the margins, among others
	if grid_changed {
		if err := w.screen.Resize(uint(size.Lines), uint(size.Columns)); err != nil {
			fmt.Fprintln(os.Stderr, "Failed to resize the screen:", err)
		}
	}
	_ = unix.IoctlSetWinsize(int(w.master.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: size.Lines, Col: size.Columns, Xpixel: size.Width, Ypixel: size.Height})
}

// The output of the program
func (w *window) output(data []byte) {
	w.forwarded = false
	if w.broken {
		w.forward(data)
		return
	}
	// The output goes to the terminal before the screen parses it, so that it
	// is not delayed, except for graphics commands, whose files the terminal
	// removes once it read them, so the screen reads them first
	parse_first := !w.parser.InGroundState() || bytes.Contains(data, []byte("\x1b_"))
	if parse_first {
		w.parser.Parse(data)
	}
	w.forward(data)
	if !parse_first {
		w.parser.Parse(data)
	}
}

// Send output of the program to the attached client, if any
func (w *window) forward(data []byte) {
	w.forwarded = true
	if c := w.client; c != nil && !c.queue(frame_data, data) {
		w.detach(c, true)
	}
}

// The state of the screen as escape codes, for a terminal that is reset
func (w *window) state() []byte {
	var b bytes.Buffer
	// reset the terminal and clear its scrollback, a client that attached
	// before can have been left with the state of the program
	b.WriteString("\x1bc\x1b[3J")
	if w.broken {
		// the state is unknown, the client gets what the program writes from now on
		b.WriteString("[kitten daemon: the screen of this window could not be restored after an error, which is in the log of the daemon]\r\n")
		return b.Bytes()
	}
	b.WriteString(w.screen.WriteState())
	for _, t := range w.title_stack {
		fmt.Fprintf(&b, "\x1b]2;%s\x1b\\\x1b[22;2t", t)
	}
	if w.title != "" || len(w.title_stack) > 0 {
		fmt.Fprintf(&b, "\x1b]2;%s\x1b\\", w.title)
	}
	if w.icon != "" {
		fmt.Fprintf(&b, "\x1b]1;%s\x1b\\", w.icon)
	}
	b.Write(w.parser.Unfinished())
	return b.Bytes()
}

func (w *window) attach(c *client, size win_size, term terminal_info) {
	// the configured colors are not part of the state, the terminal has them already
	apply_colors(&w.screen.ColorProfile, term.Colors)
	if term.DA1 != "" {
		w.da1 = term.DA1
	}
	if term.ColorScheme != "" {
		w.color_scheme = term.ColorScheme
	}
	w.owner.Store(&c.owner)
	if old := w.client; old != nil {
		at_once := !old.queue(frame_detached, nil)
		w.detach(old, at_once)
	}
	w.resize(size)
	w.client = c
	w.kitty_env = term.Kitty
	w.current.Store(c)
	c.attached.Store(true)
	c.start_frames()
	c.queue(frame_data, w.state())
}

// Stop sending to the client, at once if it is too slow
func (w *window) detach(c *client, at_once bool) {
	if w.client == c {
		w.client = nil
		w.kitty_env = nil
		w.current.Store(nil)
		c.finish(at_once)
	}
}

func (d *daemon) run_window(w *window) {
	out := make(chan []byte, 64)
	go func() {
		defer close(out)
		for {
			buf := make([]byte, 64*1024)
			n, err := w.master.Read(buf)
			if n > 0 {
				out <- buf[:n]
			}
			if err != nil {
				if errors.Is(err, unix.EINTR) || errors.Is(err, unix.EAGAIN) {
					continue
				}
				// EIO once the program and its children closed the pty
				return
			}
		}
	}()
	exited := make(chan int, 1)
	go func() {
		_ = w.cmd.Wait()
		exited <- w.cmd.ProcessState.ExitCode()
	}()
	status, waited := 0, false
	var grace <-chan time.Time
	for out != nil || !waited {
		select {
		case data, ok := <-out:
			if ok {
				if !d.safely("parsing the output of a program", func() { w.output(data) }) {
					// the screen is not used again, the output is still sent
					w.broken = true
					if !w.forwarded {
						w.forward(data)
					}
				}
			} else {
				out = nil
			}
		case status = <-exited:
			waited = true
			// processes started by the program can keep the pty open
			grace = time.After(200 * time.Millisecond)
		case <-grace:
			out = nil
		case f := <-w.ops:
			d.safely("in the loop of a window", f)
		}
	}
	if w.uid_given && !w.killed.Load() {
		// before the client is told, which acknowledges it, see read_client(),
		// as the connection can be lost before it gets it
		d.keep_exited(w, status)
	}
	if c := w.client; c != nil {
		b, _ := json.Marshal(status)
		c.wait_for_ack.Store(w.uid_given && !w.killed.Load())
		w.detach(c, !c.queue(frame_exit, b))
	}
	close(w.done)
	_ = w.master.Close()
	d.remove_window(w)
}

func (d *daemon) keep_exited(w *window, status int) {
	e := &exited_window{session: w.session.name, name: w.name, owner: w.owner_name(), argv: w.argv, status: status, expires: time.Now().Add(keep_exited_for)}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.exited[w.uid] = e
}

// Drop the exit statuses that expired, until the daemon exits
func (d *daemon) expire_exited(every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-d.empty:
			return
		case now := <-ticker.C:
			d.mu.Lock()
			maps.DeleteFunc(d.exited, func(_ string, e *exited_window) bool { return now.After(e.expires) })
			d.check_empty()
			d.mu.Unlock()
		}
	}
}

func (d *daemon) remove_window(w *window) {
	d.mu.Lock()
	defer d.mu.Unlock()
	s := w.session
	s.windows = slices.DeleteFunc(s.windows, func(x *window) bool { return x == w })
	if len(s.windows) == 0 {
		delete(d.sessions, s.name)
	}
	d.check_empty()
}

// The window with the uid of the request, in any session, or with its number or name in its session
func (d *daemon) find_window(req *request) *window {
	d.mu.Lock()
	defer d.mu.Unlock()
	if req.Uid != "" {
		for _, s := range d.sessions {
			for _, w := range s.windows {
				if w.uid == req.Uid {
					return w
				}
			}
		}
		return nil
	}
	sess, id, name := req.Session, req.Window, req.Name
	if s := d.sessions[sess]; s != nil {
		for _, w := range s.windows {
			if (name != "" && w.name == name) || (name == "" && w.id == id) {
				return w
			}
		}
	}
	return nil
}

// The window with the uid or name of the request, or a new window, in which
// case it is attached to by before_start and started is true. With both a uid
// and a name, the window with the uid, the name of a session is not used by
// two windows.
func (d *daemon) find_or_run(req *request, before_start func(*window)) (w *window, started bool, err error) {
	if req.Name != "" || req.Uid != "" {
		d.run_mu.Lock()
		defer d.run_mu.Unlock()
		if w := d.find_window(req); w != nil {
			return w, false, nil
		}
		if req.Name != "" && req.Uid != "" {
			by_name := *req
			by_name.Uid = ""
			if d.find_window(&by_name) != nil {
				return nil, false, fmt.Errorf("The session %q has a window named %q with another uid", req.Session, req.Name)
			}
		}
	}
	w, err = d.new_window(req.Session, req, before_start)
	return w, err == nil, err
}

func window_desc(req *request) string {
	if req.Uid != "" {
		return fmt.Sprintf("No window with the uid %q", req.Uid)
	}
	if req.Name != "" {
		return fmt.Sprintf("No window named %q in the session %q", req.Name, req.Session)
	}
	return fmt.Sprintf("No window %d in the session %q", req.Window, req.Session)
}

// The exit status of the window that exited with the uid while no client was attached
func (d *daemon) exited_status(uid string) (status int, found bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.exited[uid]; e != nil {
		return e.status, true
	}
	return 0, false
}

// The owner of the client that attached last to the exited window with the uid
func (d *daemon) exited_owner(uid string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.exited[uid]; e != nil {
		return e.owner
	}
	return ""
}

// The client acknowledged the exit status of the window with the uid. It is
// dropped, or kept for keep_acknowledged_for if the client asked for it, see
// request.KeepExitStatus.
func (d *daemon) acknowledge_exited(uid string, keep bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e := d.exited[uid]; e != nil {
		if !keep {
			delete(d.exited, uid)
			d.check_empty()
		} else if t := time.Now().Add(keep_acknowledged_for); t.Before(e.expires) {
			e.expires = t
		}
	}
}

// Drop the exit status of the window with the uid, when killed
func (d *daemon) forget_exited(uid string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.exited, uid)
	d.check_empty()
}

func (d *daemon) list() (ans []session_info) {
	d.mu.Lock()
	names := make([]string, 0, len(d.sessions))
	for name := range d.sessions {
		names = append(names, name)
	}
	exited := map[string][]window_info{}
	for uid, e := range d.exited {
		if _, found := d.sessions[e.session]; !found && exited[e.session] == nil {
			names = append(names, e.session)
		}
		status := e.status
		exited[e.session] = append(exited[e.session], window_info{Uid: uid, Name: e.name, Argv: e.argv, Exited: &status})
	}
	d.mu.Unlock()
	slices.Sort(names)
	for _, name := range names {
		si := session_info{Name: name}
		d.mu.Lock()
		var windows []*window
		if s := d.sessions[name]; s != nil {
			windows = slices.Clone(s.windows)
		}
		d.mu.Unlock()
		for _, w := range windows {
			wi := window_info{Id: w.id, Uid: w.uid, Name: w.name, Argv: w.argv, Cwd: w.cwd, Pid: w.cmd.Process.Pid}
			// the state of the window belongs to its loop
			if !w.run_in_loop(func() { wi.Title, wi.Client, wi.Size = w.title, w.client != nil, w.size }) {
				continue
			}
			si.Windows = append(si.Windows, wi)
		}
		slices.SortFunc(exited[name], func(a, b window_info) int { return strings.Compare(a.Uid, b.Uid) })
		si.Windows = append(si.Windows, exited[name]...)
		ans = append(ans, si)
	}
	return
}

func (d *daemon) handle(conn net.Conn) {
	keep := false
	defer func() {
		if !keep {
			_ = conn.Close()
		}
	}()
	if uc, ok := conn.(*net.UnixConn); ok {
		// not uc.File(), whose Fd() makes the socket blocking, then closing
		// it does not stop a write to a client that is frozen
		rc, err := uc.SyscallConn()
		if err != nil {
			return
		}
		uid := -1
		if cerr := rc.Control(func(fd uintptr) { uid, err = peer_uid(int(fd)) }); cerr != nil || err != nil || uid != os.Getuid() {
			return
		}
	}
	kind, payload, err := read_frame(conn, nil)
	if err != nil || kind != frame_request {
		return
	}
	var req request
	if err = json.Unmarshal(payload, &req); err != nil {
		return
	}
	c := &client{conn: conn, keep_exit_status: req.KeepExitStatus, owner: req.Owner}
	reply := func(r response) { _ = c.send(frame_request, must_json(r)) }
	if req.Version != protocol_version {
		reply(response{Error: fmt.Sprintf(
			"The daemon of the domain %q uses version %d of the protocol and this kitten version %d, end the programs in its windows to replace it",
			d.domain, protocol_version, req.Version)})
		return
	}
	if req.Uid != "" {
		if err = check_uid(req.Uid); err != nil {
			reply(response{Error: err.Error()})
			return
		}
	}
	if req.Uid != "" && req.Cmd == "run" && req.Rerun {
		// this connection is counted in handling, so the daemon does not exit
		// when this was all it had left
		d.forget_exited(req.Uid)
	}
	if req.Uid != "" && (req.Cmd == "run" || req.Cmd == "attach" || req.Cmd == "kill") {
		if status, found := d.exited_status(req.Uid); found {
			reply(response{Uid: req.Uid})
			if req.Cmd != "kill" {
				if c.send(frame_exit, must_json(status)) != nil {
					return
				}
				_ = conn.SetReadDeadline(time.Now().Add(ack_timeout))
				// after the input typed before the client got it, if any
				for {
					kind, _, err := read_frame(conn, nil)
					if err != nil {
						return
					}
					if kind == frame_exit {
						break
					}
				}
			}
			if req.Cmd == "kill" {
				if d.exited_owner(req.Uid) == req.Owner || req.Owner == "" {
					d.forget_exited(req.Uid)
				}
			} else {
				d.acknowledge_exited(req.Uid, req.KeepExitStatus)
			}
			return
		}
	}
	var w *window
	switch req.Cmd {
	case "status":
		// whether the window with the uid exists, or exited with its status kept
		if status, found := d.exited_status(req.Uid); found && req.Uid != "" {
			reply(response{Uid: req.Uid, Exited: &status})
		} else if w = d.find_window(&req); w != nil {
			reply(response{Window: w.id, Uid: w.uid})
		} else {
			reply(response{Error: window_desc(&req)})
		}
		return
	case "list":
		reply(response{Sessions: d.list()})
		return
	case "processes":
		// Not in the loop of the window, as kitty asks while drawing its tab
		// bar, and the loop may be busy with output or a slow client
		if w = d.find_window(&req); w == nil || w.has_ended() {
			reply(response{Error: window_desc(&req)})
			return
		}
		r := response{Pid: w.cmd.Process.Pid}
		if rc, err := w.master.SyscallConn(); err == nil {
			_ = rc.Control(func(fd uintptr) { r.ForegroundPgid, _ = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP) })
		}
		reply(r)
		return
	case "kitty_env":
		if w = d.find_window(&req); w == nil {
			reply(response{Error: window_desc(&req)})
			return
		}
		var r response
		if !w.run_in_loop(func() { r.Env = w.kitty_env }) {
			r = response{Error: window_desc(&req)}
		}
		reply(r)
		return
	case "run":
		if err = check_name("session", req.Session); err != nil {
			reply(response{Error: err.Error()})
			return
		}
		if req.Name != "" {
			if err = check_name("window", req.Name); err != nil {
				reply(response{Error: err.Error()})
				return
			}
		}
		started := false
		if w, started, err = d.find_or_run(&req, func(w *window) {
			reply(response{Window: w.id, Uid: w.uid})
			w.attach(c, req.Size, req.Terminal)
		}); err != nil {
			reply(response{Error: err.Error()})
			return
		}
		if started {
			keep = true
			go d.safely("reading from a client", func() { d.read_client(c, w) })
			return
		}
	case "attach", "kill":
		if w = d.find_window(&req); w == nil {
			reply(response{Error: window_desc(&req)})
			return
		}
		if req.Cmd == "kill" {
			// in the loop of the window, so that a take over is either done before the check of the owner, or after the
			// program is ended
			if !w.run_in_loop(func() {
				if req.Owner != "" && w.owner_name() != req.Owner {
					reply(response{Error: "The window was taken over by another terminal, its program was not ended"})
					return
				}
				w.killed.Store(true)
				_ = syscall.Kill(-w.cmd.Process.Pid, syscall.SIGHUP)
				reply(response{})
			}) {
				reply(response{Error: window_desc(&req)})
			}
			return
		}
	default:
		reply(response{Error: "Unknown command: " + req.Cmd})
		return
	}
	attached_elsewhere := false
	// a client that just closed its connection, such as a kitty that is
	// restarted, is detached by read_client() a moment later
	for i := 0; i == 0 || attached_elsewhere && i < 10; i++ {
		if i > 0 {
			time.Sleep(20 * time.Millisecond)
		}
		if !w.run_in_loop(func() {
			if attached_elsewhere = w.client != nil && !req.TakeOver; !attached_elsewhere {
				reply(response{Window: w.id, Uid: w.uid})
				w.attach(c, req.Size, req.Terminal)
			}
		}) {
			reply(response{Error: window_desc(&req)})
			return
		}
	}
	if attached_elsewhere {
		reply(response{Error: "The window is attached in another terminal, use --take-over to detach it from there"})
		return
	}
	keep = true
	go d.safely("reading from a client", func() { d.read_client(c, w) })
}

func must_json(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// The input and size of the terminal of an attached client, and its
// acknowledgement of the exit of the program
func (d *daemon) read_client(c *client, w *window) {
	defer func() {
		w.run_in_loop(func() { w.detach(c, true) })
		// the window may be gone, after leaving it open for the acknowledgement
		_ = c.conn.Close()
	}()
	var buf []byte
	for {
		kind, payload, err := read_frame(c.conn, buf)
		if err != nil {
			return
		}
		buf = payload[:0]
		switch kind {
		case frame_data:
			if !c.attached.Load() {
				// a client that was replaced by another
				continue
			}
			w.caps.learn(payload)
			select {
			case w.input <- bytes.Clone(payload):
			case <-w.done:
				// the program exited, keep reading for the acknowledgement
				// of the client, or until the connection is closed
			}
		case frame_exit:
			if w.uid_given {
				d.acknowledge_exited(w.uid, c.keep_exit_status)
			}
			return
		case frame_resize:
			size, err := decode_win_size(payload)
			if err != nil {
				return
			}
			w.run_in_loop(func() {
				if w.client == c {
					w.resize(size)
				}
			})
		}
	}
}

// Remove the socket left at path by a daemon that is gone. A file that is not
// a socket of ours is kept, the address may have been given by mistake.
func remove_socket(path string) error {
	st, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if st.Mode().Type() != os.ModeSocket || !owned_by_us(st) {
		return fmt.Errorf("%s exists and is not a socket of yours, refusing to replace it", path)
	}
	return os.Remove(path)
}

func serve(domain, listen_on string, scrollback uint, started chan<- error) (err error) {
	ready := false
	defer func() {
		if started != nil && !ready {
			started <- err
		}
	}()
	network, path, err := daemon_address(domain, listen_on)
	if err != nil {
		return err
	}
	// binding to an abstract socket in use fails, nothing to remove first
	if abstract := strings.HasPrefix(path, "@"); !abstract {
		// The lock is held while the daemon runs, so that of daemons started at
		// the same time only one removes a socket left behind and listens
		lock, err := os.OpenFile(path+".lock", os.O_RDWR|os.O_CREATE, 0o600)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
		for i := 0; ; i++ {
			if err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
				break
			}
			if !errors.Is(err, unix.EWOULDBLOCK) {
				return err
			}
			// a daemon that is exiting holds the lock for a moment after it
			// stopped listening
			if conn, derr := net.Dial(network, path); derr == nil || i > 100 {
				if derr == nil {
					_ = conn.Close()
				}
				return fmt.Errorf("A daemon for the domain %q is already running", domain)
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err = remove_socket(path); err != nil {
			return err
		}
		defer func() { _ = remove_socket(path) }()
	}
	l, err := net.Listen(network, path)
	if err != nil {
		if errors.Is(err, unix.EADDRINUSE) {
			return fmt.Errorf("A daemon for the domain %q is already running", domain)
		}
		return err
	}
	log_dir, err := socket_dir()
	if err != nil {
		return err
	}
	d := &daemon{domain: domain, scrollback: scrollback, sessions: map[string]*session{}, exited: map[string]*exited_window{}, empty: make(chan struct{})}
	if lf, lerr := os.OpenFile(filepath.Join(log_dir, domain+".log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600); lerr == nil {
		defer func() { _ = lf.Close() }()
		d.logger = log.New(lf, "", log.LstdFlags)
	}
	if ready = true; started != nil {
		started <- nil
	}
	go func() {
		<-d.empty
		_ = l.Close()
	}()
	go d.expire_exited(expire_every)
	for {
		conn, err := l.Accept()
		if err != nil {
			select {
			case <-d.empty:
				return nil
			default:
			}
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			continue
		}
		d.mu.Lock()
		exiting := d.exiting
		if !exiting {
			d.handling++
		}
		d.mu.Unlock()
		if exiting {
			// the client tries again, with a new daemon
			_ = conn.Close()
			continue
		}
		go func() {
			defer func() {
				d.mu.Lock()
				d.handling--
				d.check_empty()
				d.mu.Unlock()
			}()
			d.safely("handling a client", func() { d.handle(conn) })
		}()
	}
}

var _ io.Writer = reply_writer{}
