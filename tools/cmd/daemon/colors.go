package daemon

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/kovidgoyal/kitty/tools/tty"
	"github.com/kovidgoyal/kitty/tools/vt"
)

// The special colors asked of the terminal of a client, by the name OSC 21 uses for them
var special_color_names = []string{"foreground", "background", "cursor", "cursor_text", "selection_foreground", "selection_background"}

// The colors of the terminal of the client, by their OSC 21 names, and its
// replies to DA1 and the color scheme query, so that the screen answers
// queries with them while no client is attached. Terminals that do not support
// OSC 21 answer only the DA1 query sent last, and then no colors are known.
// Also returns what was typed meanwhile, which is input for the program.
func query_terminal(term *tty.Term) (terminal_info, []byte) {
	keys := make([]string, 0, 256+len(special_color_names))
	keys = append(keys, special_color_names...)
	for i := range 256 {
		keys = append(keys, strconv.Itoa(i))
	}
	q := "\x1b]21;" + strings.Join(keys, "=?;") + "=?\x1b\\\x1b[?996n\x1b[c"
	if err := term.WriteAllString(q); err != nil {
		return terminal_info{}, nil
	}
	var got []byte
	buf := make([]byte, 16*1024)
	deadline := time.Now().Add(2 * time.Second)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		n, err := term.ReadWithTimeout(buf, left)
		got = append(got, buf[:n]...)
		if err != nil || n == 0 || is_da1_reply_at_end(got) {
			break
		}
	}
	return parse_terminal_replies(got), strip_replies(got)
}

// The replies to the queries of query_terminal()
func parse_terminal_replies(got []byte) terminal_info {
	ans := terminal_info{Colors: parse_osc21_replies(got)}
	for b := got; len(b) > 0; {
		i := bytes.Index(b, []byte("\x1b[?"))
		if i < 0 {
			break
		}
		b = b[i:]
		n := reply_length(b)
		if n == 0 {
			b = b[1:]
			continue
		}
		switch r := string(b[2:n]); {
		case strings.HasPrefix(r, "?997;"):
			ans.ColorScheme = r
		case strings.HasSuffix(r, "c"):
			ans.DA1 = r
		}
		b = b[n:]
	}
	return ans
}

// Remove the replies to the queries of query_colors() from what was read,
// leaving the keys that were typed
func strip_replies(b []byte) (ans []byte) {
	for len(b) > 0 {
		i := bytes.IndexByte(b, 0x1b)
		if i < 0 {
			return append(ans, b...)
		}
		ans, b = append(ans, b[:i]...), b[i:]
		n := reply_length(b)
		if n == 0 {
			ans, b = append(ans, b[0]), b[1:]
		} else {
			b = b[n:]
		}
	}
	return
}

// The length of the reply at the start of b, an OSC 21, color scheme or DA1 reply, zero if there is none
func reply_length(b []byte) int {
	switch {
	case bytes.HasPrefix(b, []byte("\x1b]21;")):
		if e := bytes.Index(b, []byte("\x1b\\")); e > -1 {
			return e + 2
		}
		if e := bytes.IndexByte(b, '\a'); e > -1 {
			return e + 1
		}
	case bytes.HasPrefix(b, []byte("\x1b[?")):
		if e := bytes.IndexAny(b, "cn"); e > -1 && len(bytes.Trim(b[3:e], "0123456789;")) == 0 {
			return e + 1
		}
	}
	return 0
}

func is_da1_reply_at_end(b []byte) bool {
	i := bytes.LastIndex(b, []byte("\x1b[?"))
	return i > -1 && bytes.IndexByte(b[i:], 'c') > -1
}

func parse_osc21_replies(b []byte) map[string]string {
	ans := map[string]string{}
	for {
		i := bytes.Index(b, []byte("\x1b]21;"))
		if i < 0 {
			break
		}
		b = b[i+5:]
		end := bytes.IndexAny(b, "\x1b\a")
		if end < 0 {
			break
		}
		for _, kv := range strings.Split(string(b[:end]), ";") {
			if k, v, ok := strings.Cut(kv, "="); ok && v != "" && v != "?" {
				ans[k] = v
			}
		}
		b = b[end:]
	}
	return ans
}

// A color as OSC 21 gives it, rgb:rr/gg/bb
func parse_rgb(v string) (uint32, bool) {
	var r, g, b uint32
	if _, err := fmt.Sscanf(v, "rgb:%02x/%02x/%02x", &r, &g, &b); err != nil {
		return 0, false
	}
	return r<<16 | g<<8 | b, true
}

// Make the colors of the terminal of the client the configured colors of the screen
func apply_colors(cp *vt.ColorProfile, colors map[string]string) {
	if len(colors) == 0 {
		return
	}
	specials := []*vt.DynamicColor{&cp.Configured.DefaultFG, &cp.Configured.DefaultBG, &cp.Configured.CursorColor,
		&cp.Configured.CursorTextColor, &cp.Configured.HighlightFG, &cp.Configured.HighlightBG}
	for i, name := range special_color_names {
		if c, ok := parse_rgb(colors[name]); ok {
			*specials[i] = vt.DynamicColor{Type: vt.COLOR_IS_RGB, RGB: c}
		}
	}
	for i := range 256 {
		if c, ok := parse_rgb(colors[strconv.Itoa(i)]); ok {
			cp.OrigColorTable[i] = c
		}
	}
	cp.Resolve()
}
