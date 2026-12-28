#!/usr/bin/env python3
"""Build-time adapter and launcher contracts for room-fingerprint-chromium."""
import configparser
import importlib.util
import json
import os
from pathlib import Path
import stat
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
ADAPTER = HERE / "room-fingerprint-chromium"


def _load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


enable_fp = _load("enable_room_fingerprint_chromium", ADAPTER / "enable.py")
launch_fp = _load("launch_room_fingerprint_chromium", ADAPTER / "launch.py")

# From the exact official image pinned by room-fingerprint-chromium/Dockerfile.
NATIVE_CHROMIUM = """[program:chromium]
environment=HOME="/home/%(ENV_USER)s",USER="%(ENV_USER)s",DISPLAY="%(ENV_DISPLAY)s"
command=/usr/bin/chromium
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
stopsignal=INT
autorestart=true
priority=800
user=%(ENV_USER)s
stdout_logfile=/var/log/neko/chromium.log
stdout_logfile_maxbytes=100MB
stdout_logfile_backups=10
redirect_stderr=true

[program:openbox]
command=/usr/bin/openbox --config-file /etc/neko/openbox.xml
autorestart=true
"""


class RoomFingerprintChromiumAdapterTests(unittest.TestCase):
    def test_supervisor_replaces_chromium_command_and_preserves_openbox(self):
        updated, _ = enable_fp.enable(NATIVE_CHROMIUM, {"DeveloperToolsAvailability": 2})
        self.assertIn(f"command={enable_fp.LAUNCHER}\n", updated)
        self.assertNotIn("/usr/bin/chromium", updated)
        self.assertNotIn("--bwsi", updated)
        self.assertNotIn("--disable-file-system", updated)
        self.assertNotIn("--disable-software-rasterizer", updated)
        self.assertIn("[program:openbox]\ncommand=/usr/bin/openbox --config-file /etc/neko/openbox.xml\n", updated)
        self.assertIn("stopsignal=INT\n", updated)

    def test_unrelated_managed_policy_values_survive(self):
        policies = {
            "DeveloperToolsAvailability": 2,
            "URLBlocklist": ["file://*"],
            "ExtensionInstallBlocklist": ["*"],
            "PasswordManagerEnabled": False,
        }
        _, result = enable_fp.enable(NATIVE_CHROMIUM, policies)
        self.assertEqual(result, dict(policies, DeveloperToolsAvailability=0, RemoteDebuggingAllowed=True))
        self.assertEqual(policies["DeveloperToolsAvailability"], 2, "must not mutate caller state")
        json.dumps(result)

    def test_chrome_policy_symlink_points_to_chromium_policy(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            chromium_policy = root / "etc/chromium/policies/managed/policies.json"
            chromium_policy.parent.mkdir(parents=True)
            chromium_policy.write_text('{"RemoteDebuggingAllowed": true}\n')
            chrome_policy = root / "etc/opt/chrome/policies/managed/policies.json"
            enable_fp.link_chrome_policies(chromium_policy, chrome_policy)
            self.assertTrue(chrome_policy.is_symlink())
            self.assertEqual(chrome_policy.resolve(), chromium_policy.resolve())
            self.assertEqual(json.loads(chrome_policy.read_text()), {"RemoteDebuggingAllowed": True})

    def test_pinned_launcher_or_policy_drift_fails(self):
        for launcher in (
            NATIVE_CHROMIUM.replace("/usr/bin/chromium", "/usr/bin/other"),
            NATIVE_CHROMIUM.replace("--bwsi\n", ""),
            NATIVE_CHROMIUM + "  --remote-debugging-port=9999\n",
            NATIVE_CHROMIUM + "  --remote-allow-origins=*\n",
        ):
            with self.subTest(launcher=launcher), self.assertRaises(ValueError):
                enable_fp.enable(launcher, {"DeveloperToolsAvailability": 2})
        for policy in ({}, {"DeveloperToolsAvailability": 0}):
            with self.subTest(policy=policy), self.assertRaises(ValueError):
                enable_fp.enable(NATIVE_CHROMIUM, policy)

    def test_socat_preserves_chromium_host_and_origin_checks(self):
        config = configparser.ConfigParser(interpolation=None)
        config.read(ADAPTER / "relay.conf")
        relay = config["program:cdp-relay"]
        self.assertEqual(
            relay["command"],
            "/usr/bin/socat TCP4-LISTEN:9223,bind=0.0.0.0,reuseaddr,fork TCP4:127.0.0.1:9222",
        )
        self.assertEqual(relay["user"], "neko")
        self.assertTrue(relay.getboolean("stopasgroup"))
        self.assertTrue(relay.getboolean("killasgroup"))
        self.assertEqual(len(config.sections()), 1)

    def test_dockerfile_preserves_neko_v3_contract_and_pins_checksum(self):
        dockerfile = (ADAPTER / "Dockerfile").read_text()
        instructions = [
            line.strip()
            for line in dockerfile.splitlines()
            if line.strip() and not line.lstrip().startswith("#")
        ]
        self.assertIn(
            "FROM ghcr.io/m1k1o/neko/chromium:3.2.0@sha256:270face8b8111e639744fb7bcdbbf0deed227900bb89d58b2f8adfc12af8c41e",
            instructions,
        )
        self.assertFalse(
            any(line.split()[0] in ("CMD", "ENTRYPOINT", "EXPOSE", "HEALTHCHECK") for line in instructions)
        )
        copies = [line for line in instructions if line.startswith("COPY ")]
        self.assertEqual(
            copies,
            [
                "COPY launch.py /usr/local/bin/neko-fingerprint-chromium-launch",
                "COPY enable.py /tmp/neko-enable-fingerprint-chromium.py",
                "COPY relay.conf /etc/neko/supervisord/cdp-relay.conf",
            ],
        )
        self.assertIn("ARG FINGERPRINT_CHROMIUM_VERSION=158.0.8127.107", instructions)
        self.assertIn(
            "ARG FINGERPRINT_CHROMIUM_SHA256=c2a1f0aae7e04b66a9e3603275399a15c56fc701658fd9a563e0e075c8050963",
            instructions,
        )
        self.assertIn("sha256sum -c -", dockerfile)
        self.assertIn("ldd /opt/fingerprint-chromium/chrome", dockerfile)
        self.assertIn("test -x /usr/bin/socat", dockerfile)


class RoomFingerprintChromiumLauncherTests(unittest.TestCase):
    def test_seed_generation_atomic_persistence_and_restart_reuse(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp) / "profile"
            seed1 = launch_fp.resolve_seed({}, profile_dir=profile, rand_func=lambda: 987654321)
            self.assertEqual(seed1, 987654321)
            seed_file = profile / ".fingerprint-seed"
            self.assertTrue(seed_file.exists())
            self.assertEqual(seed_file.read_text().strip(), "987654321")
            mode = stat.S_IMODE(os.stat(seed_file).st_mode)
            self.assertEqual(mode, 0o600)

            # Second start reuses persisted seed rather than regenerating.
            seed2 = launch_fp.resolve_seed({}, profile_dir=profile, rand_func=lambda: 111111111)
            self.assertEqual(seed2, 987654321)

            # Explicit env override wins without clobbering persisted file.
            seed3 = launch_fp.resolve_seed({"NEKO_FINGERPRINT_SEED": "4294967295"}, profile_dir=profile)
            self.assertEqual(seed3, 4294967295)
            self.assertEqual(seed_file.read_text().strip(), "987654321")

    def test_auto_seed_range_without_stub(self):
        with tempfile.TemporaryDirectory() as tmp:
            seed = launch_fp.resolve_seed({}, profile_dir=Path(tmp))
            self.assertGreaterEqual(seed, 100000)
            self.assertLessEqual(seed, 4294967295)

    def test_defaults_and_anti_detect_flag_hygiene(self):
        with tempfile.TemporaryDirectory() as tmp:
            profile = Path(tmp)
            argv = launch_fp.build_command(
                {"DISPLAY": ":99.0"},
                profile_dir=profile,
                shm_small=False,
                rand_func=lambda: 20260001,
            )
            self.assertEqual(argv[0], "/opt/fingerprint-chromium/chrome")
            for required in (
                "--no-sandbox",
                "--window-position=0,0",
                "--display=:99.0",
                f"--user-data-dir={profile}",
                "--remote-debugging-address=127.0.0.1",
                "--remote-debugging-port=9222",
                "--no-first-run",
                "--no-default-browser-check",
                "--start-maximized",
                "--disable-blink-features=AutomationControlled",
                "--enable-unsafe-swiftshader",
                "--fingerprint=20260001",
                "--fingerprint-platform=linux",
                "--fingerprint-brand=Chrome",
                "--timezone=Asia/Shanghai",
                "--lang=zh-CN",
                "--accept-lang=zh-CN,zh,en-US,en",
                "--disable-non-proxied-udp",
            ):
                self.assertIn(required, argv)

            for forbidden in (
                "--bwsi",
                "--disable-file-system",
                "--disable-gpu",
                "--disable-software-rasterizer",
                "--disable-dev-shm-usage",
                "--headless",
                "--remote-allow-origins",
            ):
                self.assertFalse(any(a == forbidden or a.startswith(forbidden + "=") for a in argv), forbidden)

            # Linux default attaches deterministic SpoofWebGLInfo.
            enable_features = [a for a in argv if a.startswith("--enable-features=")]
            self.assertEqual(len(enable_features), 1)
            self.assertIn("SpoofWebGLInfo:vendor/", enable_features[0])

    def test_shm_small_adds_disable_dev_shm_usage(self):
        with tempfile.TemporaryDirectory() as tmp:
            argv = launch_fp.build_command({}, profile_dir=Path(tmp), shm_small=True, rand_func=lambda: 100001)
            self.assertIn("--disable-dev-shm-usage", argv)

    def test_env_overrides_and_tz_fallback(self):
        with tempfile.TemporaryDirectory() as tmp:
            env_tz = {"TZ": "America/New_York", "NEKO_FINGERPRINT_SEED": "555555"}
            argv_tz = launch_fp.build_command(env_tz, profile_dir=Path(tmp), shm_small=False)
            self.assertIn("--timezone=America/New_York", argv_tz)

            env_full = {
                "DISPLAY": ":42.0",
                "TZ": "America/New_York",
                "NEKO_FINGERPRINT_SEED": "777777",
                "NEKO_FINGERPRINT_PLATFORM": "windows",
                "NEKO_FINGERPRINT_BRAND": "Edge",
                "NEKO_FINGERPRINT_HARDWARE_CONCURRENCY": "8",
                "NEKO_FINGERPRINT_TIMEZONE": "Europe/London",
                "NEKO_FINGERPRINT_LANG": "en-GB",
                "NEKO_FINGERPRINT_ACCEPT_LANG": "en-GB,en;q=0.9,zh-CN;q=0.5",
                "NEKO_PROXY_SERVER": "socks5://127.0.0.1:1080",
                "NEKO_DISABLE_NON_PROXIED_UDP": "false",
                "NEKO_CHROMIUM_EXTRA_FLAGS": "--window-size=1280,720 --enable-features=CustomFeature",
            }
            argv = launch_fp.build_command(env_full, profile_dir=Path(tmp), shm_small=False)
            self.assertIn("--display=:42.0", argv)
            self.assertIn("--fingerprint=777777", argv)
            self.assertIn("--fingerprint-platform=windows", argv)
            self.assertIn("--fingerprint-brand=Edge", argv)
            self.assertIn("--fingerprint-hardware-concurrency=8", argv)
            self.assertIn("--timezone=Europe/London", argv)
            self.assertIn("--lang=en-GB", argv)
            self.assertIn("--accept-lang=en-GB,en,zh-CN", argv)
            self.assertIn("--proxy-server=socks5://127.0.0.1:1080", argv)
            self.assertNotIn("--disable-non-proxied-udp", argv)
            self.assertIn("--window-size=1280,720", argv)
            # Windows uses native fingerprint-chromium WebGL table, not SpoofWebGLInfo.
            self.assertIn("--enable-features=CustomFeature", argv)
            self.assertFalse(any("SpoofWebGLInfo" in a for a in argv))

    def test_linux_merges_existing_enable_features_and_respects_disable_spoofing(self):
        with tempfile.TemporaryDirectory() as tmp:
            argv = launch_fp.build_command(
                {
                    "NEKO_FINGERPRINT_SEED": "123456",
                    "NEKO_CHROMIUM_EXTRA_FLAGS": "--enable-features=SomeFeature",
                },
                profile_dir=Path(tmp),
                shm_small=False,
            )
            enable_features = [a for a in argv if a.startswith("--enable-features=")]
            self.assertEqual(len(enable_features), 1)
            self.assertTrue(enable_features[0].startswith("--enable-features=SomeFeature,SpoofWebGLInfo:"))

            argv_disabled = launch_fp.build_command(
                {
                    "NEKO_FINGERPRINT_SEED": "123456",
                    "NEKO_CHROMIUM_EXTRA_FLAGS": "--disable-spoofing=canvas,gpu",
                },
                profile_dir=Path(tmp),
                shm_small=False,
            )
            self.assertFalse(any("SpoofWebGLInfo" in a for a in argv_disabled))

    def test_invalid_env_values_fail_fast(self):
        with tempfile.TemporaryDirectory() as tmp:
            bad_cases = [
                {"NEKO_FINGERPRINT_SEED": "-1"},
                {"NEKO_FINGERPRINT_SEED": "4294967296"},
                {"NEKO_FINGERPRINT_SEED": "abc"},
                {"NEKO_FINGERPRINT_PLATFORM": "android"},
                {"NEKO_FINGERPRINT_BRAND": "Safari"},
                {"NEKO_FINGERPRINT_HARDWARE_CONCURRENCY": "0"},
                {"NEKO_FINGERPRINT_HARDWARE_CONCURRENCY": "four"},
                {"NEKO_DISABLE_NON_PROXIED_UDP": "maybe"},
                {"NEKO_FINGERPRINT_ACCEPT_LANG": ";q=0.9"},
            ]
            for env in bad_cases:
                with self.subTest(env=env), self.assertRaises(ValueError):
                    launch_fp.build_command(env, profile_dir=Path(tmp), shm_small=False)


if __name__ == "__main__":
    unittest.main(verbosity=2)
