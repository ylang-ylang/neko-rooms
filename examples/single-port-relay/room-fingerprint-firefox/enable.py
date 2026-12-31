#!/usr/bin/env python3
"""Build-time adapter replacing the pinned Firefox command with Camoucat."""
from pathlib import Path

SUPERVISOR = Path("/etc/neko/supervisord/firefox.conf")
OPENBOX = Path("/etc/neko/openbox.xml")
LAUNCHER = "/usr/local/bin/neko-fingerprint-firefox-launch"

UPSTREAM_COMMAND = (
    "command=/usr/bin/firefox --no-remote -P default --display=%(ENV_DISPLAY)s "
    "-setDefaultBrowser -width 1280 -height 720\n"
)

UPSTREAM_OPENBOX_APP = '<application class="firefox" name="Navigator" role="browser">'
UPDATED_OPENBOX_APP = '<application name="Navigator" role="browser">'


def enable(supervisor, openbox):
    """Replace pinned Firefox argv with Camoucat launcher and generalize Openbox browser rule."""
    if supervisor.count(UPSTREAM_COMMAND) != 1:
        raise ValueError("pinned native Firefox launcher changed; review the fingerprint-firefox adapter")
    if openbox.count(UPSTREAM_OPENBOX_APP) != 1:
        raise ValueError("pinned Openbox Firefox application rule changed; review the fingerprint-firefox adapter")
    updated_supervisor = supervisor.replace(UPSTREAM_COMMAND, f"command={LAUNCHER}\n")
    updated_openbox = openbox.replace(UPSTREAM_OPENBOX_APP, UPDATED_OPENBOX_APP)
    return updated_supervisor, updated_openbox


def main():
    supervisor, openbox = enable(SUPERVISOR.read_text(), OPENBOX.read_text())
    SUPERVISOR.write_text(supervisor)
    OPENBOX.write_text(openbox)


if __name__ == "__main__":
    main()
