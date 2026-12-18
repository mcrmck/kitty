// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package ssh

import (
	"context"
	"errors"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/kovidgoyal/kitty/tools/utils/shlex"
)

// The remote command that runs the remote command of the user in a window of
// kitten daemon with the uid, see the persist option
func persist_args(uid string, remote_args []string) []string {
	ans := []string{"kitten", "daemon", "run", "--session", "ssh", "--uid", uid, "--take-over", "--"}
	if len(remote_args) > 0 {
		// ssh joins them into a command line for the shell
		ans = append(ans, "sh", "-c", shlex.Quote(strings.Join(remote_args, " ")))
	}
	return ans
}

// The remote command that attaches to the window again after the connection
// was lost. It gets the exit status of the program if it exited meanwhile.
func reattach_args(uid string) []string {
	return []string{"kitten", "daemon", "attach", "--uid", uid, "--take-over"}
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

// Whether the window with the uid exists on the remote host, by running
// ssh_cmd, the ssh command line up to the host, with the status command. A
// session that ended at once may not have connected at all, as when the host
// name is wrong, which attaching again does not fix. The host may also have
// become unreachable just after connecting, so it is asked again for a while.
func window_exists(ssh_cmd []string, uid string) bool {
	cmd := append(slices.Clone(ssh_cmd), status_command(uid))
	deadline := time.Now().Add(probe_for)
	for attempt := 0; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := exec.CommandContext(ctx, cmd[0], cmd[1:]...).Run()
		cancel()
		if err == nil || !connection_lost(err) || time.Now().After(deadline) {
			// with the status command or ssh failing for good
			return err == nil
		}
		time.Sleep(reconnect_delay(attempt))
	}
}

// How long window_exists() tries to reach the host
var probe_for = time.Minute

func reconnect_delay(attempt int) time.Duration {
	return min(time.Second<<min(attempt, 5), 30*time.Second)
}
