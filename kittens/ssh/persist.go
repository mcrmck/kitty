// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package ssh

import (
	"errors"
	"os/exec"
	"strings"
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

// Whether ssh failed rather than the remote command, ssh then exits with 255
func connection_lost(err error) bool {
	exit_err, ok := errors.AsType[*exec.ExitError](err)
	return ok && exit_err.ExitCode() == 255
}

// A session that ran this long was connected, see connection_lost()
const persist_connected_after = 10 * time.Second

func reconnect_delay(attempt int) time.Duration {
	return min(time.Second<<min(attempt, 5), 30*time.Second)
}
