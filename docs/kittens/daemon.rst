Persistent sessions
=====================

.. only:: man

    Overview
    --------------

The programs in kitty windows normally end when kitty quits or crashes. With the
:option:`launch --domain` option a window runs its program in a pty of a daemon
instead, :program:`kitten daemon`, which keeps it running. kitty attaches to it
again later, with its screen, scrollback, modes and images as they are then.

For example, to open new tabs in the domain :code:`work`, add to
:file:`kitty.conf`::

    map kitty_mod+t launch --type=tab --domain=work

Windows opened from a window in a domain with :code:`--cwd=current`, such as
with :ac:`new_window_with_cwd`, are in the same domain, as are windows created
with :ref:`clone_shell`. Use :option:`launch --domain` with the value :code:`!`
to open such a window outside the domain.


Domains, sessions and windows
--------------------------------

Each domain has its own daemon, which is started when the first window of the
domain is created and exits when the programs of all its windows have ended. The
daemon groups its windows into sessions, the :ref:`kitty session <sessions>` the
window is in, or :code:`main`. Each window of the daemon has a uid, which kitty
uses to attach to it again.

The daemon of a domain listens on a socket that only you can access, in
:file:`$XDG_RUNTIME_DIR/kitty-daemon-UID/` or, if that is not available, in the
temporary directory.


Quitting and restoring
-------------------------

Closing a window or tab ends its program, as it does for any window, unless
another terminal attached to the window since, with :code:`--take-over`. Quitting
kitty, kitty crashing or closing an OS window leaves the programs running,
detached. To attach to them again, run::

    kitty --resume

This attaches to all the detached windows, in the tabs and layouts they were
in. If the detached windows are in more than one domain, it shows a list of the
sessions of the daemons to choose from. kitty saves the tabs and layouts of the
windows in domains in its cache directory shortly after a window in a domain is
created or closed, and when an OS window is closed or kitty quits, so after a
crash only the changes to the layout since then are lost. Detached windows
kitty has no saved layout for get a tab each.

The windows are also attached to again when kitty restores a session saved
with :ac:`save_as_session`, or the session saved when you log out. The session
records the domain and uid of the window, so restoring it attaches to the window
of the daemon, or runs the program the window was created with again if it has
exited, as for a window that is not in a domain. :option:`kitty --resume` never
runs anything again.

To see the windows of a domain and attach to them from any terminal::

    kitten daemon list --domain=work
    kitten daemon attach --domain=work --uid=UID

:code:`kitten daemon session-file --domain=work main` writes a kitty session
file that opens a tab for each window of the session :code:`main` of the domain,
attached to it.

While a window is detached, the daemon answers the queries programs send to the
terminal, such as for the cursor position and the colors, with the replies of
the terminal it was last attached to.


Remote control and kittens
------------------------------

The programs run in the daemon, so the :envvar:`KITTY_WINDOW_ID`,
:envvar:`KITTY_PID` and :envvar:`KITTY_LISTEN_ON` variables are not set in
their environment, those of the kitty that started them would be wrong once
another kitty attaches. Kittens run in such a window, such as :program:`kitten
@` and the :doc:`ssh kitten <ssh>`, get them from the daemon, for the kitty
the window is attached to.

Use :code:`domain:` in :ref:`match expressions <search_syntax>` to select the
windows of a domain, for example::

    kitten @ close-window --match domain:work


Over SSH
-----------

The :doc:`ssh kitten <ssh>` can run the program on the remote host in a window of
the daemon there, with the :opt:`persist <kitten-ssh.persist>` option. Then a
lost connection is a detach, the kitten reconnects and attaches to the window
again.


Limitations
-------------

The screen is restored with escape codes, so a few things the daemon cannot
express that way are lost when attaching again, such as cells whose text is not
one grapheme. The daemon keeps :opt:`scrollback_lines` lines of scrollback for
each window, as kitty does, the value of the option when the window was created.
