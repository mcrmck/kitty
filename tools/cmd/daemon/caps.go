// License: GPLv3 Copyright: 2026, Kovid Goyal, <kovid at kovidgoyal.net>

package daemon

import (
	"bytes"
	"sync"
)

// The replies of the terminal of the clients to XTGETTCAP, DCS + q, queries,
// learnt from their input, so that the screen answers the same queries while
// no client is attached. A program queries the capabilities it needs when it
// starts, mostly, so that a program started again while the client is away
// gets the same replies, and one that queries a capability not seen before
// gets told that it is not known, rather than waiting for a reply.
type terminal_caps struct {
	mu sync.Mutex
	// The replies, 1+r<name>=<value> or 0+r<name>, by the hex encoded name
	replies map[string]string
	// The start of a reply cut at the end of the input
	partial []byte
}

// The longest reply that is kept
const max_cap_reply = 4096

// The reply to the query for the hex encoded name, without the DCS and ST
func (c *terminal_caps) reply(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.replies[name]; ok {
		return r
	}
	return "0+r" + name
}

// Learn the replies in input from the terminal of a client
func (c *terminal_caps) learn(input []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.partial) > 0 {
		input = append(c.partial, input...)
		c.partial = nil
	}
	for {
		i := bytes.Index(input, []byte("\x1bP"))
		if i < 0 {
			if len(input) > 0 && input[len(input)-1] == 0x1b {
				c.partial = []byte{0x1b}
			}
			return
		}
		input = input[i+2:]
		end := bytes.Index(input, []byte("\x1b\\"))
		if end < 0 {
			if len(input) < max_cap_reply {
				c.partial = append([]byte("\x1bP"), input...)
			}
			return
		}
		r := input[:end]
		input = input[end+2:]
		if len(r) < 3 || (r[0] != '0' && r[0] != '1') || !bytes.HasPrefix(r[1:], []byte("+r")) {
			continue
		}
		if c.replies == nil {
			c.replies = map[string]string{}
		}
		// some terminals reply to all the names of a query at once
		for part := range bytes.SplitSeq(r[3:], []byte{';'}) {
			name, _, _ := bytes.Cut(part, []byte{'='})
			c.replies[string(name)] = string(r[:3]) + string(part)
		}
	}
}
