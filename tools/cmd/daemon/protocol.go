// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package daemon

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/kovidgoyal/kitty/tools/utils"
)

var _ = fmt.Print

// The messages between the daemon and its clients are frames: a byte for the
// type of the frame, the length of the payload as a big endian uint32 and the
// payload. A client starts with a request, a frame_request with a JSON
// object, which the daemon answers with a frame_request too. Attaching to a
// window then keeps the connection: the daemon sends the output of the
// program and the client its input, and its size when it changes.
const (
	frame_request = 'c'
	frame_data    = 'd'
	frame_resize  = 'r'
	// The program exited, the payload is its exit status as JSON. The client
	// sends it back, empty, once it has it.
	frame_exit = 'x'
	// Another client attached to the window
	frame_detached = 'D'
)

// Frames larger than this are refused
const max_frame_size = 64 * 1024 * 1024

// The version of the protocol, a daemon refuses the requests of clients with
// another version, as it keeps running while kitty is updated
const protocol_version = 1

type request struct {
	Version int    `json:"version"`
	Cmd     string `json:"cmd"`
	Session string `json:"session,omitempty"`
	Window  int    `json:"window,omitempty"`
	// The name of the window, run attaches to the window with the name if there is one
	Name string `json:"name,omitempty"`
	// The uid of the window, in any session. Unlike its number it is not used
	// again by a new daemon. run attaches to the window with the uid if there
	// is one, so that running again after the connection was lost while
	// running does not run the program twice, see check_uid()
	Uid  string   `json:"uid,omitempty"`
	Argv []string `json:"argv,omitempty"`
	Cwd  string   `json:"cwd,omitempty"`
	Env  []string `json:"env,omitempty"`
	Size win_size `json:"size"`
	// Attach even if the window is attached in another terminal, which is detached
	TakeOver bool `json:"take_over,omitempty"`
	// Keep the exit status of the window with the uid for a while after this
	// client acknowledged it, rather than dropping it. For a client whose
	// connection to the terminal can be lost before the terminal gets it, as
	// over ssh, see keep_acknowledged_for.
	KeepExitStatus bool `json:"keep_exit_status,omitempty"`
	// For run: if the window with the uid exited, forget its exit status and
	// run the program again, as kitty does when restoring a session
	Rerun bool `json:"rerun,omitempty"`
	// For run: the number of lines of scrollback of a new window, rather than
	// that of the daemon, see serve --scrollback
	Scrollback *uint `json:"scrollback,omitempty"`
	// For run and attach: who the client attaches for, such as a kitty
	// window. For kill: end the program only if the client that attached last
	// had this owner, so that closing a kitty window the program was taken
	// over from does not end it.
	Owner string `json:"owner,omitempty"`
	// The colors of the terminal of the client and its replies to the
	// queries the daemon answers for it while no client is attached, see
	// query_terminal()
	Terminal terminal_info `json:"terminal,omitzero"`
}

type terminal_info struct {
	Colors map[string]string `json:"colors,omitempty"`
	// The reply to DA1, CSI c, without the CSI
	DA1 string `json:"da1,omitempty"`
	// The reply to CSI ? 996 n, the color scheme preference, without the CSI
	ColorScheme string `json:"color_scheme,omitempty"`
	// The KITTY_ variables of the kitty the client runs in, for the kittens
	// run in the window, see SetKittyEnv()
	Kitty []string `json:"kitty,omitempty"`
}

type window_info struct {
	Id     int      `json:"id"`
	Uid    string   `json:"uid"`
	Name   string   `json:"name,omitempty"`
	Argv   []string `json:"argv"`
	Title  string   `json:"title"`
	Cwd    string   `json:"cwd"`
	Pid    int      `json:"pid"`
	Client bool     `json:"attached"`
	Size   win_size `json:"size"`
	// The exit status of a window that exited while no client was attached, see request.Uid
	Exited *int `json:"exited,omitempty"`
}

type session_info struct {
	Name    string        `json:"name"`
	Windows []window_info `json:"windows"`
}

type response struct {
	Error  string `json:"error,omitempty"`
	Window int    `json:"window,omitempty"`
	Uid    string `json:"uid,omitempty"`
	// The exit status of the window of the status command, if it exited
	Exited   *int           `json:"exited,omitempty"`
	Sessions []session_info `json:"sessions,omitempty"`
	// For processes: the pid of the program of the window and the foreground
	// process group of its pty, for kitty to find its processes, which run on
	// the same computer
	Pid            int `json:"pid,omitempty"`
	ForegroundPgid int `json:"foreground_pgid,omitempty"`
	// For kitty_env: the Kitty variables of the attached client, see terminal_info
	Env []string `json:"env,omitempty"`
}

type win_size struct {
	Columns, Lines, Width, Height uint16
}

func (s win_size) encode() []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint16(b, s.Columns)
	binary.BigEndian.PutUint16(b[2:], s.Lines)
	binary.BigEndian.PutUint16(b[4:], s.Width)
	binary.BigEndian.PutUint16(b[6:], s.Height)
	return b
}

func decode_win_size(b []byte) (s win_size, err error) {
	if len(b) != 8 {
		return s, fmt.Errorf("A size frame has 8 bytes, not %d", len(b))
	}
	return win_size{binary.BigEndian.Uint16(b), binary.BigEndian.Uint16(b[2:]), binary.BigEndian.Uint16(b[4:]), binary.BigEndian.Uint16(b[6:])}, nil
}

func write_frame(w io.Writer, kind byte, payload []byte) error {
	var hdr [5]byte
	hdr[0] = kind
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(payload)))
	// one write, so that frames written by different goroutines are not interleaved when the writer is locked
	_, err := w.Write(append(hdr[:], payload...))
	return err
}

func write_json_frame(w io.Writer, kind byte, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return write_frame(w, kind, b)
}

func read_frame(r io.Reader, buf []byte) (kind byte, payload []byte, err error) {
	var hdr [5]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return
	}
	sz := binary.BigEndian.Uint32(hdr[1:])
	if sz > max_frame_size {
		return 0, nil, fmt.Errorf("Frame too large: %d bytes", sz)
	}
	if cap(buf) < int(sz) {
		buf = make([]byte, sz)
	}
	payload = buf[:sz]
	_, err = io.ReadFull(r, payload)
	return hdr[0], payload, err
}

var valid_name = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)

func check_name(what, name string) error {
	if !valid_name.MatchString(name) {
		return fmt.Errorf("The name of a %s must be 1 to 64 letters, digits, underscores, dots or hyphens, not: %q", what, name)
	}
	if strings.Trim(name, "0123456789") == "" {
		// it would be taken for the id of a window
		return fmt.Errorf("The name of a %s must not be only digits, not: %q", what, name)
	}
	return nil
}

var valid_uid = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

func check_uid(uid string) error {
	if !valid_uid.MatchString(uid) {
		return fmt.Errorf("The uid of a window must be 1 to 64 letters, digits, underscores or hyphens, not: %q", uid)
	}
	return nil
}

// The directory of the sockets of the daemons of the user, which only the user can access
func socket_dir() (string, error) {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if st, err := os.Stat(base); base == "" || err != nil || !st.IsDir() {
		// it is set but missing in sessions without a login, such as su or containers
		base = os.TempDir()
	}
	dir := filepath.Join(base, "kitty-daemon-"+strconv.Itoa(os.Getuid()))
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !st.IsDir() || st.Mode().Perm() != 0o700 || !owned_by_us(st) {
		return "", fmt.Errorf("%s must be a directory that only you can access", dir)
	}
	return dir, nil
}

func socket_path(domain string) (string, error) {
	dir, err := socket_dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, domain+".sock"), nil
}

// The network and address of the daemon of the domain, from an address like
// those of listen_on, or the socket of the domain in socket_dir() if it is empty
func daemon_address(domain, spec string) (network, addr string, err error) {
	if spec == "" {
		addr, err = socket_path(domain)
		return "unix", addr, err
	}
	if network, addr, err = utils.ParseSocketAddress(os.ExpandEnv(spec)); err != nil {
		return
	}
	if network != "unix" {
		return "", "", fmt.Errorf("Only unix sockets are supported, as the daemon has no authentication or encryption for the others, not: %s", spec)
	}
	if !strings.HasPrefix(addr, "@") && !filepath.IsAbs(addr) {
		addr = filepath.Join(os.TempDir(), addr)
	}
	return
}
