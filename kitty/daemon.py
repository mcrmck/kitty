#!/usr/bin/env python
# License: GPLv3 Copyright: 2026, Kovid Goyal <kovid at kovidgoyal.net>

# Windows whose programs run in a domain of the daemon of kitten daemon, see
# launch --domain. kitty runs the client, kitten daemon run, in the window,
# and the program runs in a pty of the daemon, so that it survives kitty
# quitting or crashing. kitty itself knows only the domain and the uid of the
# window in the daemon, to attach to it again when restoring a session.

import json
import os
import re
import secrets
import socket
import struct
import subprocess
from typing import Any, NamedTuple

from .constants import clear_handled_signals, kitten_exe
from .utils import log_error

# The names of domains and sessions and the uids of windows the daemon accepts, see check_name() and check_uid() in tools/cmd/daemon
valid_name = re.compile(r'^[a-zA-Z0-9_.-]{1,64}$')
valid_uid = re.compile(r'^[a-zA-Z0-9_-]{1,64}$')
DEFAULT_SESSION = 'main'
# Keep in sync with protocol_version and the frames in tools/cmd/daemon/protocol.go
PROTOCOL_VERSION = 1
FRAME_REQUEST = b'c'


def socket_path(domain: str) -> str:
    # The socket of the daemon of the domain, see socket_dir() in tools/cmd/daemon
    base = os.environ.get('XDG_RUNTIME_DIR', '')
    if not base or not os.path.isdir(base):
        base = os.environ.get('TMPDIR') or '/tmp'
    return os.path.join(base, f'kitty-daemon-{os.getuid()}', f'{domain}.sock')


def request(domain: str, req: dict[str, Any], timeout: float = 0.5) -> dict[str, Any]:
    # Send a request to the daemon of the domain, which must be running, and return its response
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM) as s:
        s.settimeout(timeout)
        s.connect(socket_path(domain))
        payload = json.dumps({**req, 'version': PROTOCOL_VERSION}).encode()
        s.sendall(FRAME_REQUEST + struct.pack('>I', len(payload)) + payload)
        with s.makefile('rb') as f:
            hdr = f.read(5)
            if len(hdr) != 5 or hdr[:1] != FRAME_REQUEST:
                raise OSError('The daemon closed the connection without a response')
            ans: dict[str, Any] = json.loads(f.read(struct.unpack('>I', hdr[1:])[0]))
    if ans.get('error'):
        raise OSError(ans['error'])
    return ans


def check_domain(domain: str) -> str:
    if not valid_name.match(domain) or not domain.strip('0123456789'):
        raise ValueError(f'The name of a domain must be 1 to 64 letters, digits, underscores, dots or hyphens, and not only digits, not: {domain!r}')
    return domain


def check_uid(uid: str) -> str:
    if not valid_uid.match(uid):
        raise ValueError(f'The uid of a window in a domain must be 1 to 64 letters, digits, underscores or hyphens, not: {uid!r}')
    return uid


def session_for_daemon(kitty_session_name: str) -> str:
    # The session of the daemon the window is in: the kitty session it is in,
    # with the characters the daemon does not accept replaced
    name = re.sub(r'[^a-zA-Z0-9_.-]', '_', kitty_session_name)[:64]
    if not name:
        return DEFAULT_SESSION
    if not name.strip('0123456789'):
        name = ('s' + name)[:64]
    return name


class DaemonWindow(NamedTuple):
    domain: str
    uid: str
    # The session of the daemon, the windows are grouped by it in kitten daemon list
    session: str = DEFAULT_SESSION
    # True when attaching to a window that may already exist, such as when
    # restoring a session: it is attached even if attached in another
    # terminal, and its program is run again if it exited
    restore: bool = False
    # Identifies this kitty window to the daemon, so that closing it does not
    # end the program if another terminal took the window over since
    owner: str = ''
    # With restore, run the program again if it exited. Not for kitty
    # --resume, which only attaches.
    rerun: bool = True

    @classmethod
    def new(cls, domain: str, uid: str = '', kitty_session_name: str = '', rerun: bool = True) -> 'DaemonWindow':
        return cls(
            check_domain(domain),
            check_uid(uid) if uid else secrets.token_urlsafe(16),
            session_for_daemon(kitty_session_name),
            bool(uid),
            secrets.token_urlsafe(16),
            rerun,
        )

    def wrap(self, argv: list[str], scrollback_lines: int | None = None) -> list[str]:
        # The command that runs argv in the window of the daemon, or attaches
        # to it if it is running. A new window keeps scrollback_lines of
        # scrollback, as the kitty window, by default the number the daemon has.
        ans = [kitten_exe(), 'daemon', 'run', f'--domain={self.domain}', f'--session={self.session}', f'--uid={self.uid}']
        if scrollback_lines is not None:
            ans.append(f'--scrollback={scrollback_lines}')
        if self.owner:
            ans.append(f'--owner={self.owner}')
        if self.restore:
            ans.append('--take-over')
            if self.rerun:
                ans.append('--rerun')
        ans.append('--')
        return ans + argv

    def processes(self) -> tuple[int, int]:
        # The pid of the program and the foreground process group of its pty
        # in the daemon, the processes run on this computer, so the usual
        # functions get their command lines, working directories, etc.
        ans = request(self.domain, {'cmd': 'processes', 'uid': self.uid}, timeout=0.2)
        return ans['pid'], ans['foreground_pgid']

    def kill(self) -> None:
        # Hang up the program in the window of the daemon, when the kitty
        # window is closed, unless another terminal took the window over
        cmd = [kitten_exe(), 'daemon', 'kill', f'--domain={self.domain}', f'--uid={self.uid}']
        if self.owner:
            cmd.append(f'--owner={self.owner}')
        try:
            p = subprocess.Popen(
                cmd,
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                preexec_fn=clear_handled_signals,
            )
        except OSError as err:
            log_error(f'Failed to end the program of the window {self.uid} in the domain {self.domain} with error: {err}')
            return
        from .fast_data_types import monitor_pid

        monitor_pid(p.pid)
