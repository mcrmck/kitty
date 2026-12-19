// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package ssh

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/kovidgoyal/kitty/tools/utils/shlex"
)

// The remote command that runs the remote command of the user in a window of
// kitten daemon with the uid, see the persist option
func persist_args(uid string, remote_args []string) []string {
	ans := []string{"kitten", "daemon", "run", "--session", "ssh", "--uid", uid, "--take-over", "--keep-exit-status", "--"}
	if len(remote_args) > 0 {
		// ssh joins them into a command line for the shell
		ans = append(ans, "sh", "-c", shlex.Quote(strings.Join(remote_args, " ")))
	}
	return ans
}

// The remote command that attaches to the window again after the connection
// was lost. It gets the exit status of the program if it exited meanwhile.
func reattach_args(uid string) []string {
	return []string{"kitten", "daemon", "attach", "--uid", uid, "--take-over", "--keep-exit-status"}
}

// Whether ssh failed rather than the remote command, ssh then exits with 255,
// or was killed. Not by an interrupt, which the user sent. Closing the window
// hangs up the kitten too, so it does not attach again then.
func connection_lost(err error) bool {
	exit_err, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return false
	}
	if ws, ok := exit_err.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return ws.Signal() != syscall.SIGINT
	}
	return exit_err.ExitCode() == 255
}

// A session that ran this long was connected, see connection_lost()
const persist_connected_after = 10 * time.Second

// The remote command that tells whether the window with the uid exists, with
// the kitten that the bootstrap script installs if there is none in PATH
func status_command(uid string) string {
	return `sh -c 'PATH="$PATH:$HOME/.local/share/kitty-ssh-kitten/kitty/bin" exec kitten daemon status ` + uid + `'`
}

type window_state int

const (
	// ssh failed, the host may not be reachable
	window_unreachable window_state = iota
	window_running
	// with its exit status kept by the daemon
	window_exited
	// the host has no such window, or no daemon
	window_unknown
)

// The state of the window with the uid on the remote host, by running ssh_cmd,
// the ssh command line up to the host, with the status command
func window_status(ssh_cmd []string, uid string) (state window_state, status int) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := append(slices.Clone(ssh_cmd), status_command(uid))
	out, err := exec.CommandContext(ctx, cmd[0], cmd[1:]...).Output()
	if err != nil {
		if ctx.Err() != nil || connection_lost(err) {
			return window_unreachable, 0
		}
		return window_unknown, 0
	}
	if s, found := strings.CutPrefix(strings.TrimSpace(string(out)), "exited "); found {
		if status, err = strconv.Atoi(s); err == nil {
			return window_exited, status
		}
	}
	return window_running, 0
}

// As window_status(), asking again while the host cannot be reached, for a
// while. A session that ended at once may not have connected at all, as when
// the host name is wrong, or the host became unreachable just after.
func wait_for_window_status(ssh_cmd []string, uid string) (state window_state, status int) {
	deadline := time.Now().Add(probe_for)
	for attempt := 0; ; attempt++ {
		if state, status = window_status(ssh_cmd, uid); state != window_unreachable || time.Now().After(deadline) {
			return
		}
		time.Sleep(reconnect_delay(attempt))
	}
}

// How long wait_for_window_status() tries to reach the host
var probe_for = time.Minute

func reconnect_delay(attempt int) time.Duration {
	return min(time.Second<<min(attempt, 5), 30*time.Second)
}
