// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package ssh

import (
	"errors"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"
)

func TestPersistArgs(t *testing.T) {
	if got := persist_args("u", nil); !slices.Equal(got, []string{"kitten", "daemon", "run", "--session", "ssh", "--uid", "u", "--take-over", "--keep-exit-status", "--"}) {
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
	for code, want := range map[string]bool{"exit 255": true, "exit 1": false, "exit 0": false, "kill -9 $$": true, "kill -INT $$": false} {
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

func TestWindowStatus(t *testing.T) {
	probe_for = 2 * time.Second
	defer func() { probe_for = time.Minute }()
	dir := t.TempDir()
	fake := func(script string) []string {
		p := dir + "/ssh"
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		return []string{p}
	}
	for script, want := range map[string]window_state{
		"echo running": window_running, "echo exited 7": window_exited, "exit 1": window_unknown, "exit 255": window_unreachable,
	} {
		if state, status := window_status(fake(script), "u"); state != want || (state == window_exited && status != 7) {
			t.Fatalf("%s: %v %d", script, state, status)
		}
	}
	// the host comes back
	marker := dir + "/tries"
	if state, _ := wait_for_window_status(fake(`echo x >> `+marker+`; [ $(wc -l < `+marker+`) -ge 2 ] || exit 255; echo running`), "u"); state != window_running {
		t.Fatalf("the host came back: %v", state)
	}
	start := time.Now()
	if state, _ := wait_for_window_status(fake("exit 255"), "u"); state != window_unreachable || time.Since(start) < probe_for {
		t.Fatal("a host that never comes back")
	}
}
