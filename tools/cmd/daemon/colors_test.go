package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/kovidgoyal/kitty/tools/vt"
)

func TestColorQueryReplies(t *testing.T) {
	got := []byte("ab\x1b]21;foreground=rgb:12/34/56;background=;3=rgb:ab/cd/ef\x1b\\cd\x1b[A\x1b[?997;1n\x1b[?62;22c\x1b")
	ti := parse_terminal_replies(got)
	if fmt.Sprint(ti.Colors) != "map[3:rgb:ab/cd/ef foreground:rgb:12/34/56]" || ti.DA1 != "?62;22c" || ti.ColorScheme != "?997;1n" {
		t.Fatalf("replies: %+v", ti)
	}
	if typed := string(strip_replies(got)); typed != "abcd\x1b[A\x1b" {
		t.Fatalf("typed: %q", typed)
	}
}

func TestSessionArg(t *testing.T) {
	for in, want := range map[string]string{"": "''", "a b": "'a b'", "$HOME": "'$$HOME'", "plain": "plain", "it's": `'it'"'"'s'`} {
		if got := session_arg(in); got != want {
			t.Errorf("%q: %q != %q", in, got, want)
		}
	}
}

func TestTerminalCaps(t *testing.T) {
	var c terminal_caps
	// a reply cut across inputs, typed keys around them, and a reply to two names at once
	c.learn([]byte("x\x1bP1+r544e=787465726d2d6b69747479\x1b"))
	c.learn([]byte("\\y\x1bP0+r4d73\x1b\\\x1bP1+r6162=31;6364=32\x1b\\"))
	for name, want := range map[string]string{
		"544e": "1+r544e=787465726d2d6b69747479", "4d73": "0+r4d73", "6162": "1+r6162=31", "6364": "1+r6364=32",
		"6e6f6e65": "0+r6e6f6e65",
	} {
		if got := c.reply(name); got != want {
			t.Errorf("%s: %q != %q", name, got, want)
		}
	}
}

// A window with no program, to parse output into
func test_window(t *testing.T) *window {
	screen, err := vt.NewScreen(20, 5, 10)
	if err != nil {
		t.Fatal(err)
	}
	w := &window{screen: screen, da1: "?62;c"}
	w.parser = vt.NewParser(&screen_host{Screen: screen, w: w})
	w.parser.KeepUnfinished = true
	return w
}

func TestTitleStack(t *testing.T) {
	a := test_window(t)
	a.parser.Parse([]byte("\x1b]2;one\x07\x1b[22t\x1b]2;two\x07\x1b[22;2t\x1b[22;1t\x1b]2;three\x07"))
	b := test_window(t)
	b.parser.Parse(a.state())
	if fmt.Sprint(a.title, a.title_stack) != "three[one two]" || fmt.Sprint(b.title, b.title_stack) != fmt.Sprint(a.title, a.title_stack) {
		t.Fatalf("%q %q != %q %q", b.title, b.title_stack, a.title, a.title_stack)
	}
	for _, w := range []*window{a, b} {
		w.parser.Parse([]byte("\x1b[23t\x1b[23t"))
		if w.title != "one" || len(w.title_stack) != 0 {
			t.Fatalf("after popping: %q %q", w.title, w.title_stack)
		}
	}
}

func TestLookPath(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	_ = os.Mkdir(bin, 0o755)
	exe := filepath.Join(bin, "prog")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(bin, "data"), nil, 0o644)
	for _, c := range []struct{ name, path, want string }{
		{"prog", "/nonexistent:" + bin, exe},
		{"prog", "bin", exe},
		{"./bin/prog", "", exe},
		{"data", bin, ""},
		{"prog", "/nonexistent", ""},
	} {
		got, err := look_path(c.name, []string{"PATH=" + c.path}, dir)
		if c.want == "" {
			if err == nil {
				t.Errorf("%q with PATH %q: found %q", c.name, c.path, got)
			}
		} else if got != c.want {
			t.Errorf("%q with PATH %q: %q != %q (%v)", c.name, c.path, got, c.want, err)
		}
	}
	if err := check_name("window", "123"); err == nil {
		t.Error("a name of digits was accepted")
	}
}
