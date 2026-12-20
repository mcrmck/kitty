// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/kovidgoyal/kitty/tools/vt"
)

// Read data frames until they contain want, returns the frames read, of
// which only the last 64KB are kept
func read_until(t *testing.T, conn net.Conn, want string) []byte {
	t.Helper()
	var got []byte
	for {
		kind, payload, err := read_frame(conn, nil)
		if err != nil {
			t.Fatalf("did not get %q, got: %q, error: %s", want, got[max(0, len(got)-512):], err)
		}
		if kind == frame_data {
			start := max(0, len(got)-len(want))
			got = append(got, payload...)
			if bytes.Contains(got[start:], []byte(want)) {
				return got
			}
			if len(got) > 128*1024 {
				got = append(got[:0], got[len(got)-64*1024:]...)
			}
		}
	}
}

// Expire exit statuses quickly, call before start_daemon() so that they are
// restored after the daemon ended
func expire_quickly(t *testing.T, acknowledged time.Duration) {
	before := []time.Duration{keep_exited_for, keep_acknowledged_for, expire_every}
	keep_acknowledged_for, expire_every = acknowledged, 20*time.Millisecond
	t.Cleanup(func() { keep_exited_for, keep_acknowledged_for, expire_every = before[0], before[1], before[2] })
}

func start_daemon(t *testing.T) (dial func() net.Conn) {
	t.Helper()
	return start_daemon_with_scrollback(t, 100)
}

func start_daemon_with_scrollback(t *testing.T, scrollback uint) (dial func() net.Conn) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("ptys are not supported")
	}
	// not t.TempDir(), its path can be too long for a socket
	dir, err := os.MkdirTemp("", "kd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("XDG_RUNTIME_DIR", dir)
	started, served := make(chan error, 1), make(chan error, 1)
	go func() { served <- serve("test", "", scrollback, started) }()
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	dial = func() net.Conn {
		conn, err := connect("test", "", false)
		if err != nil {
			t.Fatal(err)
		}
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
		return conn
	}
	t.Cleanup(func() {
		// the programs that are still running
		if conn, err := connect("test", "", false); err == nil {
			_, _ = request_response(conn, request{Cmd: "kill", Session: "s", Name: "w"})
			_ = conn.Close()
		}
		select {
		case err := <-served:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the daemon did not end")
		}
	})
	return
}

func run_in_window(t *testing.T, conn net.Conn, script string) response {
	t.Helper()
	resp, err := request_response(conn, request{Cmd: "run", Session: "s", Name: "w",
		Size: win_size{Columns: 20, Lines: 5}, Argv: []string{"/bin/sh", "-c", script}})
	if err != nil || resp.Window == 0 {
		t.Fatalf("run: %+v %v", resp, err)
	}
	return resp
}

func attach_to(t *testing.T, conn net.Conn) {
	t.Helper()
	if resp, err := request_response(conn, request{Cmd: "attach", Session: "s", Name: "w",
		Size: win_size{Columns: 20, Lines: 5}}); err != nil || resp.Error != "" {
		t.Fatalf("attach: %+v %v", resp, err)
	}
}

func TestDaemon(t *testing.T) {
	dial := start_daemon(t)
	size := win_size{Columns: 20, Lines: 5, Width: 200, Height: 100}
	run := request{Cmd: "run", Session: "s", Name: "w", Size: size,
		Argv: []string{"/bin/sh", "-c", `printf '\033[31mhello\033[m\n'; read x; printf 'got:%s\n' "$x"; exec sleep 60`}}
	conn := dial()
	resp, err := request_response(conn, run)
	if err != nil || resp.Window == 0 || resp.Uid == "" {
		t.Fatalf("run: %+v %v", resp, err)
	}
	read_until(t, conn, "hello")
	_ = conn.Close()

	// running in the named window again attaches to it, with the state of its screen
	conn = dial()
	resp2, err := request_response(conn, run)
	if err != nil || resp2.Window != resp.Window {
		t.Fatalf("run again: %+v %v, first window: %d", resp2, err, resp.Window)
	}
	state := read_until(t, conn, "hello")
	if !bytes.Contains(state, []byte("\x1b[31mhello")) {
		t.Fatalf("the state lost the color: %q", state)
	}
	// input goes to the program
	if err = write_frame(conn, frame_data, []byte("typed\r")); err != nil {
		t.Fatal(err)
	}
	read_until(t, conn, "got:typed")

	lconn := dial()
	list, err := request_response(lconn, request{Cmd: "list"})
	_ = lconn.Close()
	if err != nil || len(list.Sessions) != 1 || len(list.Sessions[0].Windows) != 1 {
		t.Fatalf("list: %+v %v", list, err)
	}
	if w := list.Sessions[0].Windows[0]; w.Name != "w" || !w.Client || w.Size != size {
		t.Fatalf("listed window: %+v", w)
	}

	// the program is hung up when killed and the attached client gets its exit
	kconn := dial()
	if _, err = request_response(kconn, request{Cmd: "kill", Session: "s", Name: "w"}); err != nil {
		t.Fatal(err)
	}
	_ = kconn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		kind, _, err := read_frame(conn, nil)
		if err != nil {
			t.Fatalf("no exit frame: %s", err)
		}
		if kind == frame_exit {
			break
		}
	}
	// the cleanup of start_daemon() checks that it ends
}

// A client that stops reading is disconnected when another client attaches,
// it holds up the program until then, as a terminal would
func TestDaemonSlowClient(t *testing.T) {
	dial := start_daemon(t)
	slow := dial()
	run_in_window(t, slow, `read x; yes xxxxxxxxxxxxxxxxxxxxxxxxxxxxx | head -c 20000000; echo DONE; exec sleep 60`)
	// the slow client starts the output and reads none of it
	if err := write_frame(slow, frame_data, []byte("\r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second)
	conn := dial()
	attach_to(t, conn)
	read_until(t, conn, "DONE")
	// it must not be closed by the garbage collector before
	runtime.KeepAlive(slow)
}

// Queries the screen answers while no client is attached do not hold up the
// window when the program does not read the replies. Only on Linux does
// writing to a pty block when the program does not read, macOS drops the bytes.
func TestDaemonUnreadReplies(t *testing.T) {
	dial := start_daemon(t)
	conn := dial()
	run_in_window(t, conn, `read x; stty raw -echo; i=0; while [ $i -lt 20000 ]; do printf '\033[6n'; i=$((i+1)); done; echo DONE; exec sleep 60`)
	if err := write_frame(conn, frame_data, []byte("\r")); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	time.Sleep(time.Second)
	conn = dial()
	attach_to(t, conn)
	read_until(t, conn, "DONE")
}

// A program that exits at once still gives its output and exit status to
// the client that ran it, and a program run while the daemon exits, because
// its last window closed, runs in a new daemon
func TestDaemonShortLived(t *testing.T) {
	dir, err := os.MkdirTemp("", "kd")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	t.Setenv("XDG_RUNTIME_DIR", dir)
	var wg sync.WaitGroup
	var mu sync.Mutex
	var failures []string
	for i := range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fail := func(format string, args ...any) {
				mu.Lock()
				failures = append(failures, fmt.Sprintf(format, args...))
				mu.Unlock()
			}
			// as connect() would, starting a daemon in this process when none is running
			var conn net.Conn
			var resp response
			for range 200 {
				c, err := connect("short", "", false)
				if err != nil {
					started := make(chan error, 1)
					go func() { _ = serve("short", "", 100, started) }()
					_ = <-started // another one may have won the race to start
					continue
				}
				_ = c.SetDeadline(time.Now().Add(30 * time.Second))
				resp, err = request_response(c, request{Cmd: "run", Session: "s", Size: win_size{Columns: 40, Lines: 5},
					Argv: []string{"/bin/sh", "-c", fmt.Sprintf("echo hello%d; exit %d", i, i%7)}})
				if err == nil {
					conn = c
					break
				}
				_ = c.Close()
				if resp.Error != "" {
					fail("run %d: %s", i, resp.Error)
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			if conn == nil {
				fail("run %d: could not connect", i)
				return
			}
			defer func() { _ = conn.Close() }()
			var out []byte
			for {
				kind, payload, err := read_frame(conn, nil)
				if err != nil {
					fail("run %d: no exit, got: %q, error: %s", i, out, err)
					return
				}
				switch kind {
				case frame_data:
					out = append(out, payload...)
				case frame_exit:
					var status int
					_ = json.Unmarshal(payload, &status)
					if want := fmt.Sprintf("hello%d", i); !bytes.Contains(out, []byte(want)) || status != i%7 {
						fail("run %d: got %q with status %d", i, out, status)
					}
					return
				}
			}
		}()
		if i%10 == 0 {
			// let the daemon exit now and then
			time.Sleep(50 * time.Millisecond)
		}
	}
	wg.Wait()
	if len(failures) > 0 {
		t.Fatalf("%d failures, the first: %s", len(failures), failures[0])
	}
}

// DA1 is answered while no client is attached, with the reply of the terminal of the last client
func TestDaemonDetachedDA1(t *testing.T) {
	dial := start_daemon(t)
	conn := dial()
	if resp, err := request_response(conn, request{Cmd: "run", Session: "s", Name: "w", Size: win_size{Columns: 40, Lines: 5},
		Terminal: terminal_info{DA1: "?62;52;c"},
		Argv:     []string{"/bin/sh", "-c", `read x; stty raw -echo; sleep 0.5; printf '\033[c'; r=$(dd bs=1 count=10 2>/dev/null | tr '\033' E); printf 'got:%s:\r\n' "$r"; exec sleep 60`}}); err != nil || resp.Window == 0 {
		t.Fatalf("run: %+v %v", resp, err)
	}
	if err := write_frame(conn, frame_data, []byte("\r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	_ = conn.Close()
	time.Sleep(time.Second)
	conn = dial()
	attach_to(t, conn)
	read_until(t, conn, "got:E[?62;52;c:")
}

// Attaching from a terminal with another cell size rescales the placements of
// images like a change of font size, one that reports no size in pixels keeps it
func TestDaemonCellSize(t *testing.T) {
	dial := start_daemon(t)
	pixels := strings.Repeat("A", 64) // 4x4 RGB
	conn := dial()
	if resp, err := request_response(conn, request{Cmd: "run", Session: "s", Name: "w",
		Size: win_size{Columns: 20, Lines: 5, Width: 200, Height: 100},
		Argv: []string{"/bin/sh", "-c", `printf '\033_Ga=T,f=24,s=4,v=4,X=8,Y=15,q=2;` + pixels + `\033\\placed'; exec sleep 60`}}); err != nil || resp.Window == 0 {
		t.Fatalf("run: %+v %v", resp, err)
	}
	read_until(t, conn, "placed")
	_ = conn.Close()
	for _, size := range []win_size{{Columns: 20, Lines: 5, Width: 100, Height: 50}, {Columns: 20, Lines: 5}} {
		conn = dial()
		if resp, err := request_response(conn, request{Cmd: "attach", Session: "s", Name: "w", Size: size}); err != nil || resp.Error != "" {
			t.Fatalf("attach: %+v %v", resp, err)
		}
		read_until(t, conn, "X=4,Y=9,c=0,r=0,")
		_ = conn.Close()
	}
}

// Attaching to a window attached in another terminal is refused unless taking
// it over, a client that closed its connection does not count
func TestDaemonTakeOver(t *testing.T) {
	dial := start_daemon(t)
	first := dial()
	run_in_window(t, first, `echo started; exec sleep 60`)
	read_until(t, first, "started")
	req := request{Cmd: "attach", Session: "s", Name: "w", Size: win_size{Columns: 20, Lines: 5}}
	conn := dial()
	if _, err := request_response(conn, req); err == nil || !strings.Contains(err.Error(), "--take-over") {
		t.Fatalf("attaching to an attached window: %v", err)
	}
	_ = conn.Close()
	req.TakeOver = true
	second := dial()
	if _, err := request_response(second, req); err != nil {
		t.Fatal(err)
	}
	read_until(t, second, "started")
	for {
		kind, _, err := read_frame(first, nil)
		if err != nil {
			t.Fatalf("the first client was not told it was detached: %s", err)
		}
		if kind == frame_detached {
			break
		}
	}
	_ = second.Close()
	conn = dial()
	attach_to(t, conn)
	read_until(t, conn, "started")
}

// A client with another version of the protocol is refused
func TestDaemonVersion(t *testing.T) {
	dial := start_daemon(t)
	// a daemon ends only once it had windows
	run_in_window(t, dial(), `exec sleep 60`)
	conn := dial()
	if err := write_json_frame(conn, frame_request, request{Version: protocol_version + 1, Cmd: "list"}); err != nil {
		t.Fatal(err)
	}
	_, payload, err := read_frame(conn, nil)
	if err != nil || !bytes.Contains(payload, []byte("version")) {
		t.Fatalf("reply to another version: %q %v", payload, err)
	}
}

func TestDaemonAddress(t *testing.T) {
	for spec, want := range map[string]string{"unix:/x/y": "/x/y", "unix:rel": filepath.Join(os.TempDir(), "rel")} {
		if network, addr, err := daemon_address("d", spec); err != nil || network != "unix" || addr != want {
			t.Fatalf("%s: %s %s %v", spec, network, addr, err)
		}
	}
	if _, _, err := daemon_address("d", "tcp:localhost:1234"); err == nil {
		t.Fatal("tcp was accepted")
	}
}

// A change of the size in pixels only does not resize the screen, which resets the margins
func TestDaemonPixelResize(t *testing.T) {
	dial := start_daemon(t)
	conn := dial()
	if resp, err := request_response(conn, request{Cmd: "run", Session: "s", Name: "w",
		Size: win_size{Columns: 20, Lines: 5, Width: 200, Height: 100},
		Argv: []string{"/bin/sh", "-c", `printf '\033[2;4rmargins'; exec sleep 60`}}); err != nil || resp.Window == 0 {
		t.Fatalf("run: %+v %v", resp, err)
	}
	read_until(t, conn, "margins")
	_ = conn.Close()
	conn = dial()
	if _, err := request_response(conn, request{Cmd: "attach", Session: "s", Name: "w",
		Size: win_size{Columns: 20, Lines: 5, Width: 100, Height: 50}}); err != nil {
		t.Fatal(err)
	}
	read_until(t, conn, "\x1b[2;4r")
}

// A file that is not a socket is not replaced by the socket of a daemon
func TestDaemonListenOnFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "f")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	started := make(chan error, 1)
	go func() { _ = serve("file", "unix:"+path, 100, started) }()
	if err := <-started; err == nil {
		t.Fatal("a daemon listened in place of a file")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "x" {
		t.Fatalf("the file was changed: %q %v", b, err)
	}
}

// Running with the uid of a window attaches to it rather than running the
// program again, attaching by uid finds it in any session
func TestDaemonUid(t *testing.T) {
	dial := start_daemon(t)
	run := request{Cmd: "run", Session: "s", Name: "w", Uid: "u-1", Size: win_size{Columns: 20, Lines: 5},
		Argv: []string{"/bin/sh", "-c", `echo started; exec sleep 60`}}
	conn := dial()
	resp, err := request_response(conn, run)
	if err != nil || resp.Uid != "u-1" {
		t.Fatalf("run: %+v %v", resp, err)
	}
	read_until(t, conn, "started")
	_ = conn.Close()
	run.Name, run.Session = "", "other"
	conn = dial()
	if resp2, err := request_response(conn, run); err != nil || resp2.Window != resp.Window {
		t.Fatalf("run with the uid again: %+v %v, first: %+v", resp2, err, resp)
	}
	_ = conn.Close()
	conn = dial()
	if resp2, err := request_response(conn, request{Cmd: "attach", Uid: "u-1"}); err != nil || resp2.Window != resp.Window {
		t.Fatalf("attach by uid: %+v %v", resp2, err)
	}
	_ = conn.Close()
	conn = dial()
	if _, err := request_response(conn, request{Cmd: "attach", Uid: "u-2"}); err == nil {
		t.Fatal("attached to a window with another uid")
	}
	_ = conn.Close()
	conn = dial()
	if _, err := request_response(conn, request{Cmd: "attach", Uid: "u 1"}); err == nil || !strings.Contains(err.Error(), "uid") {
		t.Fatalf("an invalid uid: %v", err)
	}
	lconn := dial()
	list, err := request_response(lconn, request{Cmd: "list"})
	if err != nil || len(list.Sessions) != 1 || list.Sessions[0].Windows[0].Uid != "u-1" {
		t.Fatalf("list: %+v %v", list, err)
	}
}

// A window run with a uid that exits while no client is attached keeps its
// exit status for the next client with the uid, which does not run it again
func TestDaemonExitedWhileDetached(t *testing.T) {
	expire_quickly(t, 300*time.Millisecond)
	dial := start_daemon(t)
	// as the client of the ssh kitten, see persist_args()
	run := request{Cmd: "run", Session: "s", Uid: "u-1", Size: win_size{Columns: 20, Lines: 5},
		Argv: []string{"/bin/sh", "-c", `read x; exit 3`}, KeepExitStatus: true}
	conn := dial()
	if _, err := request_response(conn, run); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	// keeps the daemon running after the window exits
	other := dial()
	run_in_window(t, other, `exec sleep 60`)
	_ = other.Close()
	conn = dial()
	if _, err := request_response(conn, request{Cmd: "attach", Uid: "u-1"}); err != nil {
		t.Fatal(err)
	}
	if err := write_frame(conn, frame_data, []byte("\r")); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		lconn := dial()
		list, err := request_response(lconn, request{Cmd: "list"})
		_ = lconn.Close()
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range list.Sessions {
			for _, w := range s.Windows {
				if w.Uid == "u-1" && w.Exited != nil && *w.Exited == 3 {
					found = true
				}
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the exited window is not listed: %+v", list)
		}
		time.Sleep(20 * time.Millisecond)
	}
	conn = dial()
	if _, err := request_response(conn, run); err != nil {
		t.Fatal(err)
	}
	kind, payload, err := read_frame(conn, nil)
	if err != nil || kind != frame_exit || string(payload) != "3" {
		t.Fatalf("running again: %c %q %v", kind, payload, err)
	}
	// without the acknowledgement of the client it is kept
	_ = conn.Close()
	conn = dial()
	if _, err := request_response(conn, run); err != nil {
		t.Fatal(err)
	}
	if kind, payload, err = read_frame(conn, nil); err != nil || kind != frame_exit || string(payload) != "3" {
		t.Fatalf("running again without acknowledging: %c %q %v", kind, payload, err)
	}
	// clients send what was typed while querying the terminal first
	if err = write_frame(conn, frame_data, []byte("typed")); err != nil {
		t.Fatal(err)
	}
	if err = write_frame(conn, frame_exit, nil); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	// still given for a while after it was acknowledged, the client on the
	// host may not get it to the terminal
	conn = dial()
	if resp, err := request_response(conn, request{Cmd: "status", Uid: "u-1"}); err != nil || resp.Exited == nil || *resp.Exited != 3 {
		t.Fatalf("status after acknowledging: %+v %v", resp, err)
	}
	_ = conn.Close()
	time.Sleep(time.Second)
	// then the uid runs the program again
	conn = dial()
	if resp, err := request_response(conn, run); err != nil || resp.Window == 0 {
		t.Fatalf("running after the status was taken: %+v %v", resp, err)
	}
	_ = conn.Close()
	kconn := dial()
	if _, err := request_response(kconn, request{Cmd: "kill", Uid: "u-1"}); err != nil {
		t.Fatal(err)
	}
	_ = kconn.Close()
}

// Resetting the terminal after a client ends leaves the cursor where the
// program left it, on the main screen
func TestResetTerminalKeepsCursor(t *testing.T) {
	for _, before := range []string{"\x1b[4;6H", "\x1b[2;3H\x1b[?1049h\x1b[5;9H"} {
		screen, err := vt.NewScreen(20, 6, 10)
		if err != nil {
			t.Fatal(err)
		}
		p := vt.NewParser(screen)
		p.Parse([]byte(before + reset_terminal))
		if !screen.IsMainLineBuf() {
			t.Fatalf("%q: still on the alternate screen", before)
		}
		want_x, want_y := uint(5), uint(3)
		if before != "\x1b[4;6H" {
			want_x, want_y = 2, 1
		}
		if screen.Cursor.X != want_x || screen.Cursor.Y != want_y {
			t.Fatalf("%q: the cursor moved to %d,%d", before, screen.Cursor.X, screen.Cursor.Y)
		}
	}
}

// The exit status given to an attached client is kept until it acknowledges
// it, the connection can be lost before, and not longer than keep_exited_for
func TestDaemonExitAcknowledged(t *testing.T) {
	expire_quickly(t, 300*time.Millisecond)
	dial := start_daemon(t)
	keep := dial()
	run_in_window(t, keep, `exec sleep 60`)
	_ = keep.Close()
	run := request{Cmd: "run", Session: "s", Uid: "u-1", Size: win_size{Columns: 20, Lines: 5},
		Argv: []string{"/bin/sh", "-c", `read x; exit 4`}}
	conn := dial()
	if _, err := request_response(conn, run); err != nil {
		t.Fatal(err)
	}
	if err := write_frame(conn, frame_data, []byte("\r")); err != nil {
		t.Fatal(err)
	}
	for {
		kind, _, err := read_frame(conn, nil)
		if err != nil {
			t.Fatal(err)
		}
		if kind == frame_exit {
			break
		}
	}
	// lost before acknowledging
	_ = conn.Close()
	conn = dial()
	if _, err := request_response(conn, request{Cmd: "attach", Uid: "u-1"}); err != nil {
		t.Fatalf("attaching after the exit was not acknowledged: %v", err)
	}
	if kind, payload, err := read_frame(conn, nil); err != nil || kind != frame_exit || string(payload) != "4" {
		t.Fatalf("%c %q %v", kind, payload, err)
	}
	_ = write_frame(conn, frame_exit, nil)
	_ = conn.Close()

	// acknowledged by the attached client, it is dropped, or kept for a
	// while if the client asked for it
	for _, keep := range []bool{false, true} {
		run.Uid, run.KeepExitStatus = "u-3", keep
		exit_acknowledged(t, dial, run)
		c := dial()
		_, err := request_response(c, request{Cmd: "status", Uid: "u-3"})
		_ = c.Close()
		if (err == nil) != keep {
			t.Fatalf("keep: %v, status after acknowledging: %v", keep, err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		c := dial()
		_, err := request_response(c, request{Cmd: "status", Uid: "u-3"})
		_ = c.Close()
		if err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the kept exit status did not expire")
		}
		time.Sleep(20 * time.Millisecond)
	}
	run.KeepExitStatus = false

	// an exit status nobody comes back for expires
	keep_exited_for = 50 * time.Millisecond
	run.Uid, run.Argv = "u-2", []string{"/bin/sh", "-c", "exit 2"}
	conn = dial()
	if _, err := request_response(conn, run); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	time.Sleep(time.Second)
	conn = dial()
	if _, err := request_response(conn, request{Cmd: "attach", Uid: "u-2"}); err == nil {
		t.Fatal("the exit status did not expire")
	}
}

// Run the program of the request, which exits on the first input, and
// acknowledge its exit status
func exit_acknowledged(t *testing.T, dial func() net.Conn, run request) {
	t.Helper()
	conn := dial()
	defer func() { _ = conn.Close() }()
	if _, err := request_response(conn, run); err != nil {
		t.Fatal(err)
	}
	if err := write_frame(conn, frame_data, []byte("\r")); err != nil {
		t.Fatal(err)
	}
	for {
		kind, _, err := read_frame(conn, nil)
		if err != nil {
			t.Fatal(err)
		}
		if kind == frame_exit {
			break
		}
	}
	if err := write_frame(conn, frame_exit, nil); err != nil {
		t.Fatal(err)
	}
	// the daemon has handled the acknowledgement when it closes the connection
	_, _, _ = read_frame(conn, nil)
}

func TestDaemonStatus(t *testing.T) {
	dial := start_daemon(t)
	conn := dial()
	if _, err := request_response(conn, request{Cmd: "run", Session: "s", Name: "w", Uid: "u-1", Size: win_size{Columns: 20, Lines: 5},
		Argv: []string{"/bin/sh", "-c", "exec sleep 60"}}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	status := func(uid string) (response, error) {
		c := dial()
		defer func() { _ = c.Close() }()
		return request_response(c, request{Cmd: "status", Uid: uid})
	}
	if resp, err := status("u-1"); err != nil || resp.Window == 0 || resp.Exited != nil {
		t.Fatalf("running: %+v %v", resp, err)
	}
	if _, err := status("u-2"); err == nil {
		t.Fatal("an unknown uid")
	}
	if _, err := status(""); err == nil {
		t.Fatal("no uid")
	}
}

func TestDaemonNotRunning(t *testing.T) {
	to := "unix:" + filepath.Join(t.TempDir(), "nope.sock")
	if _, err := connect_to_running("x", to); err == nil || !strings.Contains(err.Error(), "No daemon is running at "+to) {
		t.Fatalf("no daemon: %v", err)
	}
	// short, for the limit on the length of socket paths
	dir, err := os.MkdirTemp("/tmp", "kd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	t.Setenv("XDG_RUNTIME_DIR", dir)
	t.Setenv("TMPDIR", dir)
	if _, err := connect_to_running("not-running", ""); err == nil || !strings.Contains(err.Error(), `No daemon is running for the domain "not-running"`) {
		t.Fatalf("no daemon for the domain: %v", err)
	}
}

func TestDaemonRerun(t *testing.T) {
	dial := start_daemon(t)
	run := request{Cmd: "run", Session: "s", Uid: "u-1", Size: win_size{Columns: 20, Lines: 5},
		Argv: []string{"/bin/sh", "-c", `sleep 0.2; exit 3`}}
	conn := dial()
	if _, err := request_response(conn, run); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		conn = dial()
		resp, err := request_response(conn, request{Cmd: "status", Uid: "u-1"})
		_ = conn.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.Exited != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the window did not exit")
		}
		time.Sleep(20 * time.Millisecond)
	}
	run.Rerun = true
	run.Argv = []string{"/bin/sh", "-c", `echo again; exec sleep 60`}
	conn = dial()
	resp, err := request_response(conn, run)
	if err != nil || resp.Window == 0 {
		t.Fatalf("rerun: %+v %v", resp, err)
	}
	read_until(t, conn, "again")
	_ = conn.Close()
	conn = dial()
	if resp, err = request_response(conn, request{Cmd: "status", Uid: "u-1"}); err != nil || resp.Exited != nil || resp.Window == 0 {
		t.Fatalf("status after rerun: %+v %v", resp, err)
	}
	_ = conn.Close()
	conn = dial()
	if _, err = request_response(conn, request{Cmd: "kill", Uid: "u-1"}); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
}

func TestDaemonProcesses(t *testing.T) {
	dial := start_daemon(t)
	conn := dial()
	resp := run_in_window(t, conn, `echo started; exec sleep 60`)
	read_until(t, conn, "started")
	q := dial()
	p, err := request_response(q, request{Cmd: "processes", Uid: resp.Uid})
	_ = q.Close()
	if err != nil || p.Pid <= 0 {
		t.Fatalf("processes: %+v %v", p, err)
	}
	// the program is the leader of the session and process group of its pty
	if p.ForegroundPgid != p.Pid {
		t.Fatalf("the foreground process group %d is not that of the program %d", p.ForegroundPgid, p.Pid)
	}
	if err = syscall.Kill(p.Pid, 0); err != nil {
		t.Fatalf("the pid %d is not that of a process: %v", p.Pid, err)
	}
	_ = conn.Close()
}

// kitty asks while drawing, so the answer does not wait for the loop of the
// window, here blocked sending output to a client that reads none of it
func TestDaemonProcessesOfBusyWindow(t *testing.T) {
	dial := start_daemon(t)
	slow := dial()
	resp := run_in_window(t, slow, `read x; yes xxxxxxxxxxxxxxxxxxxxxxxxxxxxx | head -c 20000000; exec sleep 60`)
	if err := write_frame(slow, frame_data, []byte("\r")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	q := dial()
	start := time.Now()
	p, err := request_response(q, request{Cmd: "processes", Uid: resp.Uid})
	_ = q.Close()
	if err != nil || p.Pid <= 0 {
		t.Fatalf("processes: %+v %v", p, err)
	}
	if d := time.Since(start); d > frozen_client_timeout/4 {
		t.Fatalf("processes took %s", d)
	}
	_ = slow.Close()
}

// A window run with a number of lines of scrollback keeps that many, kitty
// gives its scrollback_lines, others that of the daemon
func TestDaemonWindowScrollback(t *testing.T) {
	dial := start_daemon(t)
	three := uint(3)
	var conns []net.Conn
	for i, scrollback := range []*uint{&three, nil} {
		desc, uid := "the default", fmt.Sprint("scrollback", i)
		if scrollback != nil {
			desc = fmt.Sprint(*scrollback)
		}
		conn := dial()
		resp, err := request_response(conn, request{Cmd: "run", Session: "s", Uid: uid, Size: win_size{Columns: 20, Lines: 5}, Scrollback: scrollback,
			Argv: []string{"/bin/sh", "-c", `i=10; while [ $i -lt 40 ]; do echo L$i; i=$((i+1)); done; echo END; exec sleep 60`}})
		if err != nil || resp.Error != "" {
			t.Fatalf("run: %+v %v", resp, err)
		}
		read_until(t, conn, "END")
		_ = conn.Close()
		conn = dial()
		conns = append(conns, conn)
		if resp, err = request_response(conn, request{Cmd: "attach", Uid: uid, Size: win_size{Columns: 20, Lines: 5}}); err != nil || resp.Error != "" {
			t.Fatalf("attach: %+v %v", resp, err)
		}
		// the history holds at least as many lines as the screen, 5
		state := read_until(t, conn, "END")
		if has := bytes.Contains(state, []byte("L12")); has != (scrollback == nil) {
			t.Fatalf("scrollback: %s, the oldest line is in the state: %v", desc, has)
		}
		if !bytes.Contains(state, []byte("L33")) {
			t.Fatalf("scrollback: %s, a line in the history is not in the state: %q", desc, state)
		}
	}
	for i, conn := range conns {
		killer := dial()
		_, _ = request_response(killer, request{Cmd: "kill", Uid: fmt.Sprint("scrollback", i)})
		_ = killer.Close()
		_ = conn.Close()
	}
}

// Closing a kitty window ends its program only if no other terminal took the
// window over since, see request.Owner
func TestDaemonKillOwner(t *testing.T) {
	dial := start_daemon(t)
	size := win_size{Columns: 20, Lines: 5}
	conn := dial()
	resp, err := request_response(conn, request{Cmd: "run", Session: "s", Name: "w", Size: size, Owner: "a",
		Argv: []string{"/bin/sh", "-c", `echo started; exec sleep 60`}})
	if err != nil || resp.Error != "" {
		t.Fatalf("run: %+v %v", resp, err)
	}
	read_until(t, conn, "started")
	running := func() bool {
		// the daemon exits after its last program
		q, err := connect("test", "", false)
		if err != nil {
			return false
		}
		defer func() { _ = q.Close() }()
		r, err := request_response(q, request{Cmd: "processes", Uid: resp.Uid})
		return err == nil && r.Error == "" && syscall.Kill(r.Pid, 0) == nil
	}
	// whether it was killed
	kill := func(owner string) bool {
		q := dial()
		defer func() { _ = q.Close() }()
		_, err := request_response(q, request{Cmd: "kill", Uid: resp.Uid, Owner: owner})
		return err == nil
	}
	// b takes the window over, a closing its window does not end the program
	other := dial()
	if r, err := request_response(other, request{Cmd: "attach", Uid: resp.Uid, Size: size, TakeOver: true, Owner: "b"}); err != nil || r.Error != "" {
		t.Fatalf("attach: %+v %v", r, err)
	}
	if kill("a") {
		t.Fatal("killed by the owner it was taken over from")
	}
	time.Sleep(100 * time.Millisecond)
	if !running() {
		t.Fatal("the program was ended by the owner it was taken over from")
	}
	// b is the owner also after it detached
	_ = other.Close()
	time.Sleep(100 * time.Millisecond)
	if kill("a") || !running() {
		t.Fatal("killed by a after b detached")
	}
	if !kill("b") {
		t.Fatal("not killed by its owner")
	}
	deadline := time.Now().Add(5 * time.Second)
	for running() {
		if time.Now().After(deadline) {
			t.Fatal("the program was not ended by its owner")
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = conn.Close()
}

// With both a uid and a name, run attaches to the window with the uid, and a
// name is not used by two windows of a session
func TestDaemonNameAndUid(t *testing.T) {
	dial := start_daemon(t)
	run := func(name, uid string) (response, error) {
		conn := dial()
		resp, err := request_response(conn, request{Cmd: "run", Session: "s", Name: name, Uid: uid, TakeOver: true,
			Size: win_size{Columns: 20, Lines: 5}, Argv: []string{"/bin/sh", "-c", `exec sleep 60`}})
		_ = conn.Close()
		return resp, err
	}
	first, err := run("w", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if r, err := run("w", "u2"); err == nil {
		t.Fatalf("a second window named w: %+v", r)
	}
	for _, name := range []string{"w", "other"} {
		if r, err := run(name, "u1"); err != nil || r.Window != first.Window {
			t.Fatalf("run with the uid and the name %s: %+v %v", name, r, err)
		}
	}
	q := dial()
	defer func() { _ = q.Close() }()
	if r, err := request_response(q, request{Cmd: "list"}); err != nil || len(r.Sessions) != 1 || len(r.Sessions[0].Windows) != 1 {
		t.Fatalf("list: %+v %v", r, err)
	}
}

func TestDaemonKittyEnv(t *testing.T) {
	dial := start_daemon(t)
	conn := dial()
	resp, err := request_response(conn, request{Cmd: "run", Session: "s", Name: "w", Size: win_size{Columns: 20, Lines: 5},
		Argv: []string{"/bin/sh", "-c", `echo started; exec sleep 60`}, Terminal: terminal_info{Kitty: []string{"KITTY_PID=123", "KITTY_WINDOW_ID=4"}}})
	if err != nil {
		t.Fatal(err)
	}
	read_until(t, conn, "started")
	for _, k := range kitty_var_names {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
	}
	t.Setenv("KITTY_DAEMON_DOMAIN", "test")
	t.Setenv("KITTY_DAEMON_SESSION", "s")
	t.Setenv("KITTY_DAEMON_WINDOW", strconv.Itoa(resp.Window))
	SetKittyEnv()
	if os.Getenv("KITTY_PID") != "123" || os.Getenv("KITTY_WINDOW_ID") != "4" {
		t.Fatalf("SetKittyEnv() set: %q %q", os.Getenv("KITTY_PID"), os.Getenv("KITTY_WINDOW_ID"))
	}
	// those of the attached client only
	_ = conn.Close()
	deadline := time.Now().Add(10 * time.Second)
	for {
		q := dial()
		r, err := request_response(q, request{Cmd: "kitty_env", Session: "s", Window: resp.Window})
		_ = q.Close()
		if err != nil {
			t.Fatal(err)
		}
		if len(r.Env) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the variables of the detached client are kept: %v", r.Env)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
