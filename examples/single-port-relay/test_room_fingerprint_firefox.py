#!/usr/bin/env python3
"""Build-time adapter and launcher contracts for room-fingerprint-firefox (Camoucat)."""
import importlib.util
import json
import os
from pathlib import Path
import stat
import tempfile
import unittest

HERE = Path(__file__).resolve().parent
ADAPTER = HERE / "room-fingerprint-firefox"


def _load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


enable_ff = _load("enable_room_fingerprint_firefox", ADAPTER / "enable.py")
launch_ff = _load("launch_room_fingerprint_firefox", ADAPTER / "launch.py")

# From the exact official image pinned by room-fingerprint-firefox/Dockerfile.
NATIVE_FIREFOX = """[program:firefox]
environment=HOME="/home/%(ENV_USER)s",USER="%(ENV_USER)s",DISPLAY="%(ENV_DISPLAY)s"
command=/usr/bin/firefox --no-remote -P default --display=%(ENV_DISPLAY)s -setDefaultBrowser -width 1280 -height 720
stopsignal=INT
autorestart=true
priority=800
user=%(ENV_USER)s
stdout_logfile=/var/log/neko/firefox.log
stdout_logfile_maxbytes=100MB
stdout_logfile_backups=10
redirect_stderr=true

[program:openbox]
command=/usr/bin/openbox --config-file /etc/neko/openbox.xml
autorestart=true
"""

NATIVE_OPENBOX = """<openbox_config>
<applications>
    <application class="firefox" name="Navigator" role="browser">
      <decor>no</decor>
      <maximized>true</maximized>
      <focus>yes</focus>
      <layer>normal</layer>
    </application>
</applications>
</openbox_config>
"""


def _stub_generator(calls):
    def generate(*, seed, platform, canvas_noise, binary_path):
        calls.append((seed, platform, canvas_noise, str(binary_path)))
        config = {
            "navigator.userAgent": f"Mozilla/5.0 ({platform}; seed-{seed}) Gecko/20100101 Firefox/159.0",
            "navigator.platform": "Linux x86_64" if platform == "linux" else "Win32",
            "navigator.hardwareConcurrency": 8,
            "webGl:vendor": "Intel",
            "webGl:renderer": "Mesa Intel(R) UHD Graphics 630 (CFL GT2)",
            "screen.width": 1920,
            "screen.height": 1080,
            "window.outerWidth": 1920,
            "window.outerHeight": 1040,
            "window.innerWidth": 1920,
            "window.innerHeight": 955,
            "fonts": ["DejaVu Sans", "Liberation Sans"],
        }
        prefs = {
            "webgl.force-enabled": True,
            "webgl.enable-webgl2": True,
            "layout.css.devPixelsPerPx": "1.25",
            "privacy.baselineFingerprintingProtection.overrides": (
                "+CanvasImageExtractionPrompt" if canvas_noise else ""
            ),
        }
        return config, prefs

    return generate


def _make_fake_camoucat_dir(root):
    camou_dir = Path(root) / "opt-camoucat"
    for group in ("L", "LM", "LMW", "LW", "W", "MW", "M"):
        (camou_dir / "fonts" / group).mkdir(parents=True)
    (camou_dir / "fonts" / "groups.json").write_text(
        json.dumps(
            {
                "readBy": {
                    "lin": ["L", "LM", "LMW", "LW"],
                    "win": ["LMW", "LW", "MW", "W"],
                    "mac": ["LM", "LMW", "M", "MW"],
                }
            }
        ),
        encoding="utf-8",
    )
    for platform in ("linux", "windows", "macos"):
        fc_dir = camou_dir / "fontconfig" / platform
        fc_dir.mkdir(parents=True)
        (fc_dir / "fonts.conf").write_text(
            '<fontconfig>\n\t<dir prefix="cwd">fonts</dir>\n</fontconfig>\n',
            encoding="utf-8",
        )
    return camou_dir


def _decode_env_json(env_map, prefix):
    parts = []
    idx = 1
    while f"{prefix}{idx}" in env_map:
        parts.append(env_map[f"{prefix}{idx}"])
        idx += 1
    return json.loads("".join(parts))


class RoomFingerprintFirefoxAdapterTests(unittest.TestCase):
    def test_supervisor_and_openbox_adaptation(self):
        updated_sup, updated_ob = enable_ff.enable(NATIVE_FIREFOX, NATIVE_OPENBOX)
        self.assertIn(f"command={enable_ff.LAUNCHER}\n", updated_sup)
        self.assertNotIn("/usr/bin/firefox", updated_sup)
        self.assertIn("[program:openbox]\ncommand=/usr/bin/openbox --config-file /etc/neko/openbox.xml\n", updated_sup)
        self.assertIn("stopsignal=INT\n", updated_sup)
        self.assertIn('<application name="Navigator" role="browser">', updated_ob)
        self.assertNotIn('class="firefox"', updated_ob)
        self.assertIn("<maximized>true</maximized>", updated_ob)

    def test_pinned_launcher_or_openbox_drift_fails(self):
        with self.assertRaises(ValueError):
            enable_ff.enable(NATIVE_FIREFOX.replace("/usr/bin/firefox", "/usr/bin/other"), NATIVE_OPENBOX)
        with self.assertRaises(ValueError):
            enable_ff.enable(NATIVE_FIREFOX, NATIVE_OPENBOX.replace('class="firefox"', 'class="other"'))

    def test_dockerfile_preserves_neko_v3_contract_and_pins_checksum(self):
        dockerfile = (ADAPTER / "Dockerfile").read_text(encoding="utf-8")
        instructions = [
            line.strip()
            for line in dockerfile.splitlines()
            if line.strip() and not line.lstrip().startswith("#")
        ]
        self.assertIn(
            "FROM ghcr.io/m1k1o/neko/firefox:3.2.0@sha256:140328f67f2e52a3bd32a142068a07630366941a9c5b3d082c31c77fc5c29276",
            instructions,
        )
        self.assertFalse(
            any(line.split()[0] in ("CMD", "ENTRYPOINT", "EXPOSE", "HEALTHCHECK") for line in instructions)
        )
        copies = [line for line in instructions if line.startswith("COPY ")]
        self.assertEqual(
            copies,
            [
                "COPY launch.py /usr/local/bin/neko-fingerprint-firefox-launch",
                "COPY enable.py /tmp/neko-enable-fingerprint-firefox.py",
            ],
        )
        self.assertIn("ARG CAMOUCAT_VERSION=v159.0-beta.54", instructions)
        self.assertIn(
            "ARG CAMOUCAT_SHA256=120c0be0073fb6918fd4af8b0c643cc43454146e39546c59b9b2ae41881e4336",
            instructions,
        )
        self.assertIn("sha256sum -c -", dockerfile)
        self.assertIn("ldd /opt/camoucat/camoucat-bin", dockerfile)


class RoomFingerprintFirefoxLauncherTests(unittest.TestCase):
    def test_seed_and_identity_persistence_across_restarts(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            profile = root / "profile"
            downloads = root / "downloads"
            cache = root / "cache"
            camou_dir = _make_fake_camoucat_dir(root)
            calls = []
            gen = _stub_generator(calls)

            argv1, env1 = launch_ff.build_launch_spec(
                {"DISPLAY": ":99.0"},
                profile_dir=profile,
                downloads_dir=downloads,
                camoucat_dir=camou_dir,
                cache_dir=cache,
                rand_func=lambda: 987654321,
                identity_generator=gen,
            )
            self.assertEqual(len(calls), 1)
            self.assertEqual(calls[0][:3], (987654321, "linux", True))
            seed_file = profile / ".fingerprint-seed"
            identity_file = profile / ".camoucat-identity.json"
            self.assertEqual(seed_file.read_text(encoding="utf-8").strip(), "987654321")
            self.assertEqual(stat.S_IMODE(os.stat(seed_file).st_mode), 0o600)
            self.assertEqual(stat.S_IMODE(os.stat(identity_file).st_mode), 0o600)

            # Second start reuses persisted seed and persisted identity without regenerating.
            argv2, env2 = launch_ff.build_launch_spec(
                {"DISPLAY": ":99.0"},
                profile_dir=profile,
                downloads_dir=downloads,
                camoucat_dir=camou_dir,
                cache_dir=cache,
                rand_func=lambda: 111111111,
                identity_generator=gen,
            )
            self.assertEqual(len(calls), 1)
            self.assertEqual(argv1, argv2)
            self.assertEqual(_decode_env_json(env1, "CAMOU_CONFIG_"), _decode_env_json(env2, "CAMOU_CONFIG_"))
            self.assertEqual(_decode_env_json(env1, "CAMOU_PREFS_"), _decode_env_json(env2, "CAMOU_PREFS_"))

            # Explicit seed override regenerates in-memory without clobbering persisted files.
            _, env3 = launch_ff.build_launch_spec(
                {"DISPLAY": ":99.0", "NEKO_FINGERPRINT_SEED": "4294967295"},
                profile_dir=profile,
                downloads_dir=downloads,
                camoucat_dir=camou_dir,
                cache_dir=cache,
                identity_generator=gen,
            )
            self.assertEqual(len(calls), 2)
            self.assertEqual(calls[1][0], 4294967295)
            self.assertEqual(seed_file.read_text(encoding="utf-8").strip(), "987654321")
            self.assertEqual(json.loads(identity_file.read_text(encoding="utf-8"))["seed"], 987654321)
            self.assertIn("seed-4294967295", _decode_env_json(env3, "CAMOU_CONFIG_")["navigator.userAgent"])

    def test_defaults_webrtc_leak_protection_fontconfig_and_dynamic_screen(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            profile = root / "profile"
            downloads = root / "downloads"
            cache = root / "cache"
            camou_dir = _make_fake_camoucat_dir(root)
            calls = []

            argv, child_env = launch_ff.build_launch_spec(
                {"DISPLAY": ":99.0"},
                profile_dir=profile,
                downloads_dir=downloads,
                camoucat_dir=camou_dir,
                cache_dir=cache,
                rand_func=lambda: 20260001,
                identity_generator=_stub_generator(calls),
            )
            self.assertEqual(
                argv,
                [
                    str(camou_dir / "camoucat-bin"),
                    "--no-remote",
                    "--profile",
                    str(profile),
                    "--display=:99.0",
                ],
            )
            cfg = _decode_env_json(child_env, "CAMOU_CONFIG_")
            prefs = _decode_env_json(child_env, "CAMOU_PREFS_")

            self.assertEqual(cfg["timezone"], "Asia/Shanghai")
            self.assertEqual(child_env["TZ"], "Asia/Shanghai")
            self.assertEqual(cfg["navigator.language"], "zh-CN")
            self.assertEqual(cfg["locale:language"], "zh")
            self.assertEqual(cfg["locale:region"], "CN")
            self.assertEqual(cfg["locale:all"], "zh-CN,zh,en-US,en")
            self.assertEqual(cfg["headers.Accept-Language"], "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7")
            self.assertEqual(cfg["webGl:vendor"], "Intel")
            # Dynamic screen keys stripped by default for Neko resizing.
            for key in ("screen.width", "screen.height", "window.outerWidth", "window.innerHeight"):
                self.assertNotIn(key, cfg)
            self.assertNotIn("layout.css.devPixelsPerPx", prefs)

            # Browser WebRTC blocked by default without touching Neko host WebRTC.
            self.assertFalse(prefs["media.peerconnection.enabled"])
            self.assertTrue(prefs["media.peerconnection.ice.no_host"])
            self.assertTrue(prefs["media.peerconnection.ice.default_address_only"])
            self.assertTrue(prefs["media.peerconnection.ice.obfuscate_host_addresses"])
            self.assertEqual(prefs["network.proxy.type"], 0)
            self.assertEqual(prefs["browser.download.dir"], str(downloads))
            self.assertFalse(prefs["privacy.sanitize.sanitizeOnShutdown"])

            # OS-gated fontconfig includes only Linux's 4 groups.
            fc_path = Path(child_env["FONTCONFIG_FILE"])
            self.assertTrue(fc_path.is_file())
            fc_text = fc_path.read_text(encoding="utf-8")
            for group in ("L", "LM", "LMW", "LW"):
                self.assertIn(f"<dir>{camou_dir / 'fonts' / group}</dir>", fc_text)
            for forbidden in ("W", "M", "MW"):
                self.assertNotIn(f"<dir>{camou_dir / 'fonts' / forbidden}</dir>", fc_text)

    def test_env_overrides_proxy_tz_lang_platform_and_lock_screen(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            camou_dir = _make_fake_camoucat_dir(root)
            calls = []
            argv, child_env = launch_ff.build_launch_spec(
                {
                    "DISPLAY": ":42.0",
                    "TZ": "America/New_York",
                    "NEKO_FINGERPRINT_SEED": "777777",
                    "NEKO_FINGERPRINT_PLATFORM": "windows",
                    "NEKO_FINGERPRINT_HARDWARE_CONCURRENCY": "12",
                    "NEKO_FINGERPRINT_TIMEZONE": "Europe/London",
                    "NEKO_FINGERPRINT_LANG": "en-GB",
                    "NEKO_FINGERPRINT_ACCEPT_LANG": "en-GB,en;q=0.9",
                    "NEKO_FINGERPRINT_LOCK_SCREEN": "true",
                    "NEKO_FINGERPRINT_CANVAS_NOISE": "false",
                    "NEKO_PROXY_SERVER": "socks5://127.0.0.1:1080",
                    "NEKO_DISABLE_NON_PROXIED_UDP": "false",
                    "NEKO_FIREFOX_EXTRA_FLAGS": "--new-window https://example.com",
                },
                profile_dir=root / "profile",
                downloads_dir=root / "downloads",
                camoucat_dir=camou_dir,
                cache_dir=root / "cache",
                identity_generator=_stub_generator(calls),
            )
            self.assertIn("--display=:42.0", argv)
            self.assertIn("--new-window", argv)
            self.assertIn("https://example.com", argv)
            self.assertEqual(calls[0][:3], (777777, "windows", False))

            cfg = _decode_env_json(child_env, "CAMOU_CONFIG_")
            prefs = _decode_env_json(child_env, "CAMOU_PREFS_")
            self.assertEqual(cfg["timezone"], "Europe/London")
            self.assertEqual(child_env["TZ"], "Europe/London")
            self.assertEqual(cfg["navigator.language"], "en-GB")
            self.assertEqual(cfg["locale:language"], "en")
            self.assertEqual(cfg["locale:region"], "GB")
            self.assertEqual(cfg["navigator.hardwareConcurrency"], 12)
            self.assertEqual(cfg["screen.width"], 1920)
            self.assertTrue(prefs["media.peerconnection.enabled"])
            self.assertEqual(prefs["network.proxy.type"], 1)
            self.assertEqual(prefs["network.proxy.socks"], "127.0.0.1")
            self.assertEqual(prefs["network.proxy.socks_port"], 1080)
            self.assertEqual(prefs["network.proxy.socks_version"], 5)
            self.assertTrue(prefs["network.proxy.socks_remote_dns"])

            # Windows fontconfig includes W, LW, MW, LMW only.
            fc_text = Path(child_env["FONTCONFIG_FILE"]).read_text(encoding="utf-8")
            for group in ("W", "LW", "MW", "LMW"):
                self.assertIn(f"<dir>{camou_dir / 'fonts' / group}</dir>", fc_text)
            self.assertNotIn(f"<dir>{camou_dir / 'fonts' / 'L'}</dir>", fc_text)

    def test_http_proxy_and_tz_fallback(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            camou_dir = _make_fake_camoucat_dir(root)
            _, child_env = launch_ff.build_launch_spec(
                {
                    "TZ": "America/New_York",
                    "NEKO_FINGERPRINT_SEED": "555555",
                    "NEKO_PROXY_SERVER": "http://proxy.internal:8080",
                },
                profile_dir=root / "profile",
                downloads_dir=root / "downloads",
                camoucat_dir=camou_dir,
                cache_dir=root / "cache",
                identity_generator=_stub_generator([]),
            )
            cfg = _decode_env_json(child_env, "CAMOU_CONFIG_")
            prefs = _decode_env_json(child_env, "CAMOU_PREFS_")
            self.assertEqual(cfg["timezone"], "America/New_York")
            self.assertEqual(prefs["network.proxy.type"], 1)
            self.assertEqual(prefs["network.proxy.http"], "proxy.internal")
            self.assertEqual(prefs["network.proxy.http_port"], 8080)
            self.assertEqual(prefs["network.proxy.ssl"], "proxy.internal")
            self.assertEqual(prefs["network.proxy.ssl_port"], 8080)

    def test_invalid_env_values_fail_fast(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            camou_dir = _make_fake_camoucat_dir(root)
            bad_cases = [
                {"NEKO_FINGERPRINT_SEED": "-1"},
                {"NEKO_FINGERPRINT_SEED": "4294967296"},
                {"NEKO_FINGERPRINT_SEED": "abc"},
                {"NEKO_FINGERPRINT_PLATFORM": "android"},
                {"NEKO_FINGERPRINT_HARDWARE_CONCURRENCY": "0"},
                {"NEKO_FINGERPRINT_CANVAS_NOISE": "maybe"},
                {"NEKO_FINGERPRINT_LOCK_SCREEN": "nope"},
                {"NEKO_DISABLE_NON_PROXIED_UDP": "maybe"},
                {"NEKO_FINGERPRINT_LANG": "not_a_valid_tag_12345"},
                {"NEKO_FINGERPRINT_ACCEPT_LANG": ";q=0.9"},
                {"NEKO_PROXY_SERVER": "ftp://proxy:21"},
                {"NEKO_PROXY_SERVER": "http://user:pass@proxy:8080"},
                {"NEKO_PROXY_SERVER": "socks5://:1080"},
            ]
            for env in bad_cases:
                with self.subTest(env=env), self.assertRaises(ValueError):
                    launch_ff.build_launch_spec(
                        env,
                        profile_dir=root / "profile",
                        downloads_dir=root / "downloads",
                        camoucat_dir=camou_dir,
                        cache_dir=root / "cache",
                        identity_generator=_stub_generator([]),
                    )


if __name__ == "__main__":
    unittest.main(verbosity=2)
