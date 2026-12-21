#!/usr/bin/env python
# License: GPLv3 Copyright: 2026, Kovid Goyal <kovid at kovidgoyal.net>

# kitty --resume: attach to the windows of the daemons of the domains that no
# terminal is attached to, such as after kitty quit or crashed, see
# launch --domain.
#
# The daemons know the windows, but not the tabs and layouts they were in. So
# every kitty instance saves, for each of its OS windows that has windows in a
# domain, a session with just those windows, in a file in resume_dir(). It is
# saved shortly after a window in a domain is created or closed and when the
# OS window is closed or kitty quits, so after a crash only the layout changes
# since the last window was created or closed are lost. The file of an OS
# window is deleted when it no longer has any windows in a domain, but not
# when the OS window is closed, as its windows are then detached.
#
# Resuming uses the newest file that has a window, for each detached window.
# Detached windows that are in no file, for example as the file was lost, get
# a tab each. Files none of whose windows are running in their daemon any
# more are deleted.

import glob
import json
import os
import secrets
import time
from collections.abc import Iterable, Iterator
from contextlib import suppress
from typing import TYPE_CHECKING, Any, NamedTuple

from .constants import cache_dir
from .daemon import request, socket_path
from .utils import log_error

if TYPE_CHECKING:
    from .session import Session
    from .tabs import TabManager
    from .typing_compat import BossType


# The files of this kitty instance are named by it and the id of the OS window
instance_id = f'{os.getpid()}-{secrets.token_hex(4)}'
# Saving is delayed by this many seconds after a window in a domain is created or closed, so that loading a session saves once
SAVE_DELAY = 1.0
save_timer_id = 0


def resume_dir() -> str:
    return os.path.join(cache_dir(), 'daemon-resume')


def layout_path(os_window_id: int) -> str:
    return os.path.join(resume_dir(), f'{instance_id}-{os_window_id}.json')


def save_os_window(tm: 'TabManager') -> None:
    # Save the session of the windows in a domain of the OS window, or delete
    # the file of the OS window if it has none
    from .session import default_save_as_session_opts

    windows = frozenset(w for tab in tm for w in tab if w.child.daemon)
    path = layout_path(tm.os_window_id)
    if not windows:
        with suppress(FileNotFoundError):
            os.remove(path)
        return
    lines = tm.serialize_state_as_session('', windows, default_save_as_session_opts(), is_first=True)
    data = {
        'saved_at': time.time(),
        'windows': {w.child.daemon.uid: w.child.daemon.domain for w in windows if w.child.daemon},
        'session': '\n'.join(lines),
    }
    from .config import atomic_save

    try:
        os.makedirs(resume_dir(), mode=0o700, exist_ok=True)
        atomic_save(json.dumps(data).encode(), path)
    except OSError as err:
        log_error(f'Failed to save the windows in domains of the OS window {tm.os_window_id} to {path} with error: {err}')


def save_all(timer_id: int | None = None) -> None:
    global save_timer_id
    save_timer_id = 0
    from .fast_data_types import get_boss

    boss: BossType = get_boss()
    for tm in boss.all_tab_managers:
        save_os_window(tm)


def schedule_save() -> None:
    # Called when a window in a domain is created or closed
    global save_timer_id
    if not save_timer_id:
        from .fast_data_types import add_timer

        save_timer_id = add_timer(save_all, SAVE_DELAY, False)


class DetachedWindow(NamedTuple):
    domain: str
    session: str
    uid: str
    title: str
    cwd: str


def running_domains() -> Iterator[str]:
    # The domains whose daemon has a socket in the usual place, see socket_path()
    for path in sorted(glob.glob(os.path.join(glob.escape(os.path.dirname(socket_path('x'))), '*.sock'))):
        yield os.path.basename(path)[:-5]


def daemon_windows(domain: str) -> list[dict[str, Any]] | None:
    # The windows of all the sessions of the daemon of the domain, with the
    # name of their session, or None if it is not running
    try:
        sessions = request(domain, {'cmd': 'list'}, timeout=2).get('sessions') or ()
    except (OSError, ValueError):
        return None
    return [{**w, 'session': s['name']} for s in sessions for w in s.get('windows') or ()]


def find_detached() -> tuple[list[DetachedWindow], dict[str, set[str]]]:
    # The windows no terminal is attached to, of all running daemons, and the
    # uids of all the running windows of each running daemon
    detached: list[DetachedWindow] = []
    running: dict[str, set[str]] = {}
    for domain in running_domains():
        windows = daemon_windows(domain)
        if windows is None:
            continue
        running[domain] = {w['uid'] for w in windows if w.get('exited') is None}
        for w in windows:
            if w.get('exited') is None and not w.get('attached'):
                detached.append(DetachedWindow(domain, w['session'], w['uid'], w.get('title') or '', w.get('cwd') or ''))
    return detached, running


class SavedLayout(NamedTuple):
    path: str
    saved_at: float
    # uid -> domain
    windows: dict[str, str]
    session: str


def saved_layouts() -> list[SavedLayout]:
    # The saved files, newest first
    ans = []
    for path in glob.glob(os.path.join(glob.escape(resume_dir()), '*.json')):
        try:
            with open(path, 'rb') as f:
                data = json.loads(f.read())
            ans.append(SavedLayout(path, float(data['saved_at']), dict(data['windows']), str(data['session'])))
        except Exception as err:
            log_error(f'Ignoring the invalid saved layout of windows in domains {path} with error: {err}')
    ans.sort(key=lambda x: x.saved_at, reverse=True)
    return ans


def remove_stale_layouts(layouts: Iterable[SavedLayout], running: dict[str, set[str]]) -> None:
    # Delete the files none of whose windows are running. A file of a domain
    # whose daemon could not be asked is kept, unless no daemon is running for
    # it at all.
    domains = set(running_domains())
    for x in layouts:
        if not any(uid in running.get(domain, ()) or (domain in domains and domain not in running) for uid, domain in x.windows.items()):
            with suppress(OSError):
                os.remove(x.path)


def sessions_for(windows: Iterable[DetachedWindow], layouts: Iterable[SavedLayout] = ()) -> list['Session']:
    # The sessions that attach to the windows, an OS window each, in the tabs
    # and layouts they were last saved in
    from .fast_data_types import get_options
    from .launch import LaunchSpec
    from .session import Session, parse_session

    opts = get_options()
    wanted = {(w.domain, w.uid): w for w in windows}
    ans: list[Session] = []
    for layout in layouts:
        if not any((domain, uid) in wanted for uid, domain in layout.windows.items()):
            continue
        try:
            sessions = tuple(parse_session(layout.session, opts))
        except Exception as err:
            log_error(f'Ignoring the invalid saved layout of windows in domains {layout.path} with error: {err}')
            continue
        for s in sessions:
            kept_tabs = []
            focus_tab = s.active_tab_idx
            if s.focus_tab_spec is not None:
                with suppress(ValueError):
                    focus_tab = int(s.focus_tab_spec)
            new_focus_tab = 0
            for i, t in enumerate(s.tabs):
                active = t.windows[t.active_window_idx] if 0 <= t.active_window_idx < len(t.windows) else None
                kept = []
                for ws in t.windows:
                    spec = ws.launch_spec
                    if isinstance(spec, LaunchSpec) and (key := (spec.opts.domain or '', spec.opts.domain_uid or '')) in wanted:
                        del wanted[key]
                        # if it exits before kitty attaches, it is not run again, see daemon_window_for_launch()
                        setattr(spec.opts, 'domain_attach_only', True)
                        kept.append(ws)
                if kept:
                    t.active_window_idx = kept.index(active) if active in kept else -1
                    t.windows = kept
                    if i == focus_tab:
                        new_focus_tab = len(kept_tabs)
                    kept_tabs.append(t)
            if kept_tabs:
                s.tabs = kept_tabs
                s.active_tab_idx = new_focus_tab
                s.focus_tab_spec = None
                s.num_of_windows_in_definition = sum(len(t.windows) for t in kept_tabs)
                ans.append(s)
    if wanted:
        s = Session()
        for w in wanted.values():
            s.add_tab(opts, w.title)
            args = ['--domain', w.domain, '--domain-uid', w.uid]
            if w.cwd:
                args += ['--cwd', w.cwd]
            s.add_window(args)
            spec = s.tabs[-1].windows[-1].launch_spec
            assert isinstance(spec, LaunchSpec)
            setattr(spec.opts, 'domain_attach_only', True)
        s.num_of_windows_in_definition = len(wanted)
        ans.append(s)
    return ans


class Resume(NamedTuple):
    # The sessions to start with, if there is nothing to choose
    sessions: list['Session']
    # The choices for the user, if any, a label and the sessions for it
    choices: list[tuple[str, list['Session']]]
    # Why there is nothing to resume, if there isn't
    error: str = ''


def prepare_resume() -> Resume:
    # What kitty --resume starts with. Reconnects to all the detached windows
    # if they are all in one domain, otherwise offers a choice of the sessions
    # of the daemons.
    detached, running = find_detached()
    layouts = saved_layouts()
    remove_stale_layouts(layouts, running)
    if not detached:
        if running:
            return Resume([], [], 'All the windows in the running daemons are attached in terminals already.')
        return Resume([], [], 'There are no running daemons to resume, see launch --domain.')
    domains = {w.domain for w in detached}
    if len(domains) == 1:
        return Resume(sessions_for(detached, layouts), [])
    choices = []
    groups: dict[tuple[str, str], list[DetachedWindow]] = {}
    for w in detached:
        groups.setdefault((w.domain, w.session), []).append(w)
    for (domain, session), windows in sorted(groups.items()):
        n = len(windows)
        choices.append((f'{domain}: {session} ({n} window{"s" if n > 1 else ""})', sessions_for(windows, layouts)))
    choices.append((f'All of them ({len(detached)} windows)', sessions_for(detached, layouts)))
    return Resume([], choices)


def load_sessions(boss: 'BossType', sessions: Iterable['Session'], replace_tab_of_window_id: int = 0) -> None:
    # Open the sessions, the first in the active OS window, which replaces the
    # tab of the window with the id if it is the only window there, as it was
    # opened only to show the choices
    tm = boss.active_tab_manager
    old_tab = None
    if replace_tab_of_window_id and (w := boss.window_id_map.get(replace_tab_of_window_id)) and (old_tab := w.tabref()):
        if len(old_tab) != 1:
            old_tab = None
    for i, s in enumerate(sessions):
        if i == 0 and tm is not None:
            tm.add_tabs_from_session(s)
        else:
            boss.add_os_window(s)
    if old_tab is not None and old_tab.tab_manager_ref() is not None:
        boss.close_tab_no_confirm(old_tab)


def offer_choices(boss: 'BossType', resume: Resume) -> None:
    # Show the choices of kitty --resume, after kitty started with its usual first window
    w = boss.active_window
    window_id = w.id if w else 0

    def done(sessions: list['Session'] | str | None) -> None:
        if isinstance(sessions, list):
            load_sessions(boss, sessions, window_id)

    boss.choose_entry(
        'Choose the windows to attach to',
        ((sessions, label) for label, sessions in resume.choices),
        done,
        subtitle='Windows in the daemons of several domains are detached',
    )
