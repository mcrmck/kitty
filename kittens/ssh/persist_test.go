// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package ssh

import (
	"errors"
	"os/exec"
	"slices"
	"testing"
	"time"
)

func TestPersistArgs(t *testing.T) {
	if got := persist_args("u", nil); !slices.Equal(got, []string{"kitten", "daemon", "run", "--session", "ssh", "--uid", "u", "--take-over", "--"}) {
		t.Fatalf("no remote command: %#v", got)
	}
	got := persist_args("u", []string{"cd x &&", "echo 'a b'"})
	if want := []string{"sh", "-c", `'cd x && echo '"'"'a b'"'"''`}; !slices.Equal(got[len(got)-3:], want) {
		t.Fatalf("remote command: %#v", got)
	}
	// the arguments are joined into a command line for the shell by ssh, run it with sh
	out, err := exec.Command("sh", "-c", "set -- "+got[len(got)-1]+`; printf %s "$1"`).Output()
	if err != nil || string(out) != "cd x && echo 'a b'" {
		t.Fatalf("the quoted command: %q %v", out, err)
	}
}

func TestConnectionLost(t *testing.T) {
	for code, want := range map[string]bool{"exit 255": true, "exit 1": false, "exit 0": false} {
		if got := connection_lost(exec.Command("sh", "-c", code).Run()); got != want {
			t.Fatalf("%s: %v", code, got)
		}
	}
	if connection_lost(errors.New("other")) {
		t.Fatal("an error that is not an exit status")
	}
	if reconnect_delay(0) != time.Second || reconnect_delay(3) != 8*time.Second || reconnect_delay(100) != 30*time.Second {
		t.Fatal("reconnect delays")
	}
}
