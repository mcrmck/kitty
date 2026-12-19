#!/usr/bin/env python
# License: GPLv3 Copyright: 2026, Kovid Goyal <kovid at kovidgoyal.net>

# Windows whose programs run in a domain of the daemon of kitten daemon, see
# launch --domain. kitty runs the client, kitten daemon run, in the window,
# and the program runs in a pty of the daemon, so that it survives kitty
# quitting or crashing. kitty itself knows only the domain and the uid of the
# window in the daemon, to attach to it again when restoring a session.

import re
import secrets
import subprocess
from typing import NamedTuple

from .constants import clear_handled_signals, kitten_exe
from .utils import log_error

# The names of domains and sessions and the uids of windows the daemon accepts, see check_name() and check_uid() in tools/cmd/daemon
valid_name = re.compile(r'^[a-zA-Z0-9_.-]{1,64}$')
valid_uid = re.compile(r'^[a-zA-Z0-9_-]{1,64}$')
DEFAULT_SESSION = 'main'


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

    @classmethod
    def new(cls, domain: str, uid: str = '', kitty_session_name: str = '') -> 'DaemonWindow':
        return cls(check_domain(domain), check_uid(uid) if uid else secrets.token_urlsafe(16), session_for_daemon(kitty_session_name), bool(uid))

    def wrap(self, argv: list[str]) -> list[str]:
        # The command that runs argv in the window of the daemon, or attaches to it if it is running
        ans = [kitten_exe(), 'daemon', 'run', f'--domain={self.domain}', f'--session={self.session}', f'--uid={self.uid}']
        if self.restore:
            ans += ['--take-over', '--rerun']
        ans.append('--')
        return ans + argv

    def kill(self) -> None:
        # Hang up the program in the window of the daemon, when the kitty window is closed
        try:
            p = subprocess.Popen(
                [kitten_exe(), 'daemon', 'kill', f'--domain={self.domain}', f'--uid={self.uid}'],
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
