#!/usr/bin/env python3
"""Build-time adapter replacing the pinned Chromium command with fingerprint-chromium."""
import json
from pathlib import Path

SUPERVISOR = Path("/etc/neko/supervisord/chromium.conf")
POLICIES = Path("/etc/chromium/policies/managed/policies.json")
CHROME_POLICIES = Path("/etc/opt/chrome/policies/managed/policies.json")
LAUNCHER = "/usr/local/bin/neko-fingerprint-chromium-launch"

UPSTREAM_COMMAND = """command=/usr/bin/chromium
  --no-sandbox
  --window-position=0,0
  --display=%(ENV_DISPLAY)s
  --user-data-dir=/home/neko/.config/chromium
  --no-first-run
  --start-maximized
  --bwsi
  --force-dark-mode
  --disable-file-system
  --disable-gpu
  --disable-software-rasterizer
  --disable-dev-shm-usage
"""


def enable(supervisor, policies):
    """Replace the pinned Chromium argv with the fingerprint launcher; keep openbox and unrelated policies."""
    if (supervisor.count(UPSTREAM_COMMAND) != 1
            or "--remote-debugging" in supervisor
            or "--remote-allow-origins" in supervisor):
        raise ValueError("pinned native Chromium launcher changed; review the fingerprint-chromium adapter")
    if policies.get("DeveloperToolsAvailability") != 2:
        raise ValueError("pinned Chromium DevTools policy changed; review the fingerprint-chromium adapter")
    updated_policies = dict(policies, DeveloperToolsAvailability=0, RemoteDebuggingAllowed=True)
    updated_supervisor = supervisor.replace(UPSTREAM_COMMAND, f"command={LAUNCHER}\n")
    return updated_supervisor, updated_policies


def link_chrome_policies(chromium_policies=POLICIES, chrome_policies=CHROME_POLICIES):
    """Ensure /etc/opt/chrome/policies/managed/policies.json points to the managed policy file."""
    chrome_policies = Path(chrome_policies)
    chromium_policies = Path(chromium_policies)
    chrome_policies.parent.mkdir(parents=True, exist_ok=True)
    if chrome_policies.exists() or chrome_policies.is_symlink():
        chrome_policies.unlink()
    chrome_policies.symlink_to(chromium_policies)


def main():
    supervisor, policies = enable(SUPERVISOR.read_text(), json.loads(POLICIES.read_text()))
    SUPERVISOR.write_text(supervisor)
    POLICIES.write_text(json.dumps(policies, indent=2) + "\n")
    link_chrome_policies()


if __name__ == "__main__":
    main()
