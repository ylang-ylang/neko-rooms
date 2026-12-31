#!/opt/camoucat-venv/bin/python3
"""Per-room launcher for daijro/camoucat (Firefox) inside Neko v3."""
import hashlib
import json
import os
from pathlib import Path
import random
import re
import secrets
import shlex
import sys
from urllib.parse import urlsplit

CAMOUCAT_DIR = Path("/opt/camoucat")
CAMOUCAT_BIN = CAMOUCAT_DIR / "camoucat-bin"
DEFAULT_PROFILE_DIR = Path("/home/neko/profile")
DEFAULT_DOWNLOADS_DIR = Path("/home/neko/Downloads")
DEFAULT_CACHE_DIR = Path("/home/neko/.cache/camoucat")
SEED_FILENAME = ".fingerprint-seed"
IDENTITY_FILENAME = ".camoucat-identity.json"
IDENTITY_SCHEMA = 1

AUTO_SEED_MIN = 100000
UINT32_MAX = 4294967295
ENV_CHUNK_SIZE = 32767

ALLOWED_PLATFORMS = ("linux", "windows", "macos")
PLATFORM_TO_OS_KEY = {"linux": "lin", "windows": "win", "macos": "mac"}
DEFAULT_PLATFORM = "linux"
DEFAULT_TIMEZONE = "Asia/Shanghai"
DEFAULT_LANG = "zh-CN"
DEFAULT_ACCEPT_LANG = "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7"

# Screen/window dimensions are stripped by default so Neko's live Xorg screen
# and Openbox dynamic resizing stay coherent with CSS/DOM viewport queries.
DYNAMIC_SCREEN_KEYS = (
    "screen.availHeight",
    "screen.availWidth",
    "screen.availTop",
    "screen.availLeft",
    "screen.height",
    "screen.width",
    "window.outerHeight",
    "window.outerWidth",
    "window.innerHeight",
    "window.innerWidth",
    "window.screenX",
    "window.screenY",
)

ALLOWED_PROXY_SCHEMES = ("http", "https", "socks4", "socks5", "socks5h")


def parse_uint32(raw, name):
    value = raw.strip()
    if not re.fullmatch(r"\d+", value):
        raise ValueError(f"{name} must be an unsigned 32-bit integer, got {raw!r}")
    parsed = int(value)
    if parsed > UINT32_MAX:
        raise ValueError(f"{name} must be <= {UINT32_MAX}, got {parsed}")
    return parsed


def parse_positive_int(raw, name):
    value = raw.strip()
    if not re.fullmatch(r"\d+", value) or int(value) < 1:
        raise ValueError(f"{name} must be a positive integer, got {raw!r}")
    return int(value)


def parse_bool(raw, name):
    value = raw.strip().lower()
    if value in ("1", "true", "yes", "on"):
        return True
    if value in ("0", "false", "no", "off"):
        return False
    raise ValueError(f"{name} must be a boolean (true/false), got {raw!r}")


def normalize_accept_lang(raw):
    """Extract ordered unique BCP-47 tags from an Accept-Language header string."""
    codes = []
    for part in raw.split(","):
        code = part.split(";", 1)[0].strip()
        if code and code not in codes:
            codes.append(code)
    if not codes:
        raise ValueError(f"NEKO_FINGERPRINT_ACCEPT_LANG must contain at least one language tag, got {raw!r}")
    return ",".join(codes)


def parse_lang_tag(raw):
    """Parse a BCP-47 language tag like 'zh-CN', 'en-US', or 'zh-Hans-CN'."""
    value = raw.strip().replace("_", "-")
    if not re.fullmatch(r"[A-Za-z]{2,3}(?:-[A-Za-z]{4})?(?:-(?:[A-Za-z]{2}|\d{3}))?", value):
        raise ValueError(f"NEKO_FINGERPRINT_LANG must be a valid BCP-47 tag (e.g. zh-CN, en-US), got {raw!r}")
    parts = value.split("-")
    language = parts[0].lower()
    script = None
    region = None
    if len(parts) == 2:
        if len(parts[1]) == 4:
            script = parts[1].title()
        else:
            region = parts[1].upper()
    elif len(parts) == 3:
        script = parts[1].title()
        region = parts[2].upper()
    canonical = "-".join(p for p in (language, script, region) if p)
    return canonical, language, script, region


def parse_proxy_prefs(raw):
    """Translate NEKO_PROXY_SERVER URL into Firefox network.proxy.* preferences."""
    value = raw.strip()
    if not value:
        return {"network.proxy.type": 0}
    parsed = urlsplit(value)
    scheme = parsed.scheme.lower()
    if scheme not in ALLOWED_PROXY_SCHEMES:
        raise ValueError(
            f"NEKO_PROXY_SERVER scheme must be one of {', '.join(ALLOWED_PROXY_SCHEMES)}, got {raw!r}"
        )
    if parsed.username is not None or parsed.password is not None:
        raise ValueError("NEKO_PROXY_SERVER with embedded credentials is not supported by Firefox proxy prefs")
    host = parsed.hostname
    if not host:
        raise ValueError(f"NEKO_PROXY_SERVER must include a host, got {raw!r}")
    try:
        port = parsed.port
    except ValueError as error:
        raise ValueError(f"NEKO_PROXY_SERVER has invalid port: {raw!r}") from error
    if port is None:
        default_ports = {"http": 80, "https": 443, "socks4": 1080, "socks5": 1080, "socks5h": 1080}
        port = default_ports[scheme]
    prefs = {
        "network.proxy.type": 1,
        "network.proxy.no_proxies_on": "localhost, 127.0.0.1",
        "network.proxy.http": "",
        "network.proxy.http_port": 0,
        "network.proxy.ssl": "",
        "network.proxy.ssl_port": 0,
        "network.proxy.socks": "",
        "network.proxy.socks_port": 0,
    }
    if scheme in ("http", "https"):
        prefs["network.proxy.http"] = host
        prefs["network.proxy.http_port"] = port
        prefs["network.proxy.ssl"] = host
        prefs["network.proxy.ssl_port"] = port
        prefs["network.proxy.share_proxy_settings"] = True
    else:
        prefs["network.proxy.socks"] = host
        prefs["network.proxy.socks_port"] = port
        prefs["network.proxy.socks_version"] = 4 if scheme == "socks4" else 5
        prefs["network.proxy.socks_remote_dns"] = True
        prefs["network.proxy.share_proxy_settings"] = False
    return prefs


def _write_file_atomic(target_path, content, mode=0o600):
    target_path = Path(target_path)
    target_path.parent.mkdir(parents=True, exist_ok=True)
    tmp_path = target_path.parent / f".{target_path.name}.{os.getpid()}.{secrets.token_hex(6)}.tmp"
    fd = os.open(str(tmp_path), os.O_WRONLY | os.O_CREAT | os.O_EXCL, mode)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(content)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(str(tmp_path), str(target_path))
    except Exception:
        try:
            tmp_path.unlink()
        except OSError:
            pass
        raise


def resolve_seed(env, profile_dir=DEFAULT_PROFILE_DIR, rand_func=None):
    override = env.get("NEKO_FINGERPRINT_SEED", "").strip()
    if override:
        return parse_uint32(override, "NEKO_FINGERPRINT_SEED")

    seed_path = Path(profile_dir) / SEED_FILENAME
    if seed_path.exists():
        stored = seed_path.read_text(encoding="utf-8").strip()
        if stored:
            return parse_uint32(stored, str(seed_path))

    if rand_func is not None:
        seed = int(rand_func())
        if seed < AUTO_SEED_MIN or seed > UINT32_MAX:
            raise ValueError(f"generated seed out of range: {seed}")
    else:
        seed = secrets.randbelow(UINT32_MAX - AUTO_SEED_MIN + 1) + AUTO_SEED_MIN

    _write_file_atomic(seed_path, f"{seed}\n", mode=0o600)
    return seed


def _decode_chunked_json(env_map, prefix):
    chunks = []
    index = 1
    while True:
        part = env_map.get(f"{prefix}{index}")
        if part is None:
            break
        chunks.append(part)
        index += 1
    if not chunks:
        return {}
    return json.loads("".join(chunks))


def encode_chunked_json(data, prefix, ensure_ascii=False, chunk_size=ENV_CHUNK_SIZE):
    if not data:
        return {}
    payload = json.dumps(data, ensure_ascii=ensure_ascii, separators=(",", ":"), sort_keys=True)
    return {
        f"{prefix}{(i // chunk_size) + 1}": payload[i : i + chunk_size]
        for i in range(0, len(payload), chunk_size)
    }


def generate_camoucat_identity(seed, platform, canvas_noise, binary_path=CAMOUCAT_BIN):
    """Generate a coherent Camoucat fingerprint and startup prefs via camoucore."""
    # Lazy import so host unit tests run with pure Python stdlib.
    from camoucore.camoucat.utils import launch_options

    random_state = random.getstate()
    try:
        random.seed(seed)
        opts = launch_options(
            os=platform,
            executable_path=Path(binary_path),
            canvas_noise=canvas_noise,
            exclude_addons=["UBO"],
            headless=False,
            i_know_what_im_doing=True,
        )
    finally:
        random.setstate(random_state)

    env_map = opts.get("env") or {}
    config = _decode_chunked_json(env_map, "CAMOU_CONFIG_")
    prefs = dict(opts.get("firefox_user_prefs") or {})
    return config, prefs


def load_or_create_identity(
    profile_dir,
    seed,
    platform,
    canvas_noise,
    binary_path=CAMOUCAT_BIN,
    identity_generator=None,
    persist=True,
):
    """Load persisted identity if it matches (seed, platform, canvas_noise); otherwise generate."""
    identity_path = Path(profile_dir) / IDENTITY_FILENAME
    if identity_path.exists():
        try:
            stored = json.loads(identity_path.read_text(encoding="utf-8"))
        except (OSError, ValueError):
            stored = None
        if (
            isinstance(stored, dict)
            and stored.get("schema") == IDENTITY_SCHEMA
            and stored.get("seed") == seed
            and stored.get("platform") == platform
            and stored.get("canvas_noise") == canvas_noise
            and isinstance(stored.get("config"), dict)
            and isinstance(stored.get("prefs"), dict)
        ):
            return dict(stored["config"]), dict(stored["prefs"])

    generator = identity_generator or generate_camoucat_identity
    config, prefs = generator(
        seed=seed,
        platform=platform,
        canvas_noise=canvas_noise,
        binary_path=binary_path,
    )
    if persist:
        record = {
            "schema": IDENTITY_SCHEMA,
            "seed": seed,
            "platform": platform,
            "canvas_noise": canvas_noise,
            "config": config,
            "prefs": prefs,
        }
        _write_file_atomic(identity_path, json.dumps(record, indent=2, sort_keys=True) + "\n", mode=0o600)
    return dict(config), dict(prefs)


def build_fontconfig(platform, camoucat_dir=CAMOUCAT_DIR, cache_dir=DEFAULT_CACHE_DIR):
    """Generate an OS-gated runtime fontconfig pointing only at that OS's bundled font groups."""
    camoucat_dir = Path(camoucat_dir)
    fonts_dir = camoucat_dir / "fonts"
    fontconfig_src = camoucat_dir / "fontconfig" / platform / "fonts.conf"
    if not fontconfig_src.is_file():
        return None

    os_key = PLATFORM_TO_OS_KEY[platform]
    scan_dirs = []
    groups_path = fonts_dir / "groups.json"
    if groups_path.is_file():
        groups = json.loads(groups_path.read_text(encoding="utf-8")).get("readBy", {}).get(os_key, [])
        for group in groups:
            candidate = fonts_dir / group
            if candidate.is_dir():
                scan_dirs.append(str(candidate))
    if not scan_dirs:
        scan_dirs = [str(fonts_dir)]

    template = fontconfig_src.read_text(encoding="utf-8")
    rendered = template.replace(
        '<dir prefix="cwd">fonts</dir>',
        "\n\t".join(f"<dir>{directory}</dir>" for directory in scan_dirs),
    )

    cache_dir = Path(cache_dir)
    cache_dir.mkdir(parents=True, exist_ok=True)
    digest = hashlib.sha256(rendered.encode("utf-8")).hexdigest()[:12]
    runtime_conf = cache_dir / f"fonts-{platform}-{digest}.conf"
    if not runtime_conf.exists() or runtime_conf.read_text(encoding="utf-8") != rendered:
        _write_file_atomic(runtime_conf, rendered, mode=0o644)
    return str(runtime_conf)


def build_launch_spec(
    env=None,
    profile_dir=DEFAULT_PROFILE_DIR,
    downloads_dir=DEFAULT_DOWNLOADS_DIR,
    camoucat_dir=CAMOUCAT_DIR,
    cache_dir=DEFAULT_CACHE_DIR,
    rand_func=None,
    identity_generator=None,
):
    """Build (argv, child_env) for execve() of Camoucat inside Neko v3."""
    env = os.environ if env is None else env
    profile_dir = Path(profile_dir)
    downloads_dir = Path(downloads_dir)
    camoucat_dir = Path(camoucat_dir)
    binary_path = camoucat_dir / "camoucat-bin"

    display = env.get("DISPLAY", ":99.0").strip() or ":99.0"
    explicit_seed = bool(env.get("NEKO_FINGERPRINT_SEED", "").strip())
    seed = resolve_seed(env, profile_dir=profile_dir, rand_func=rand_func)

    platform = env.get("NEKO_FINGERPRINT_PLATFORM", "").strip().lower() or DEFAULT_PLATFORM
    if platform not in ALLOWED_PLATFORMS:
        raise ValueError(
            f"NEKO_FINGERPRINT_PLATFORM must be one of {', '.join(ALLOWED_PLATFORMS)}, got {platform!r}"
        )

    canvas_noise_raw = env.get("NEKO_FINGERPRINT_CANVAS_NOISE", "").strip()
    canvas_noise = (
        parse_bool(canvas_noise_raw, "NEKO_FINGERPRINT_CANVAS_NOISE") if canvas_noise_raw else True
    )

    lock_screen_raw = env.get("NEKO_FINGERPRINT_LOCK_SCREEN", "").strip()
    lock_screen = (
        parse_bool(lock_screen_raw, "NEKO_FINGERPRINT_LOCK_SCREEN") if lock_screen_raw else False
    )

    hc_raw = env.get("NEKO_FINGERPRINT_HARDWARE_CONCURRENCY", "").strip()
    hardware_concurrency = (
        parse_positive_int(hc_raw, "NEKO_FINGERPRINT_HARDWARE_CONCURRENCY") if hc_raw else None
    )

    timezone = (
        env.get("NEKO_FINGERPRINT_TIMEZONE", "").strip()
        or env.get("TZ", "").strip()
        or DEFAULT_TIMEZONE
    )
    lang_raw = env.get("NEKO_FINGERPRINT_LANG", "").strip() or DEFAULT_LANG
    lang, lang_code, lang_script, lang_region = parse_lang_tag(lang_raw)

    accept_lang_raw = env.get("NEKO_FINGERPRINT_ACCEPT_LANG", "").strip() or DEFAULT_ACCEPT_LANG
    accept_lang_codes = normalize_accept_lang(accept_lang_raw)

    proxy_prefs = parse_proxy_prefs(env.get("NEKO_PROXY_SERVER", ""))

    disable_udp_raw = env.get("NEKO_DISABLE_NON_PROXIED_UDP", "").strip()
    disable_non_proxied_udp = (
        parse_bool(disable_udp_raw, "NEKO_DISABLE_NON_PROXIED_UDP") if disable_udp_raw else True
    )

    extra_raw = env.get("NEKO_FIREFOX_EXTRA_FLAGS", "").strip()
    extra_flags = shlex.split(extra_raw) if extra_raw else []

    config, prefs = load_or_create_identity(
        profile_dir=profile_dir,
        seed=seed,
        platform=platform,
        canvas_noise=canvas_noise,
        binary_path=binary_path,
        identity_generator=identity_generator,
        persist=not explicit_seed,
    )

    if not lock_screen:
        for key in DYNAMIC_SCREEN_KEYS:
            config.pop(key, None)
        prefs.pop("layout.css.devPixelsPerPx", None)

    # Dynamic runtime overrides for timezone, locale, hardware concurrency, proxy, WebRTC, and downloads.
    config["timezone"] = timezone
    config["navigator.language"] = lang
    config["locale:language"] = lang_code
    if lang_region:
        config["locale:region"] = lang_region
    else:
        config.pop("locale:region", None)
    if lang_script:
        config["locale:script"] = lang_script
    else:
        config.pop("locale:script", None)
    config["locale:all"] = accept_lang_codes
    config["headers.Accept-Language"] = accept_lang_raw
    if hardware_concurrency is not None:
        config["navigator.hardwareConcurrency"] = hardware_concurrency

    prefs.update(
        {
            "intl.locale.requested": lang,
            "intl.accept_languages": accept_lang_codes,
            "browser.download.folderList": 2,
            "browser.download.dir": str(downloads_dir),
            "browser.download.useDownloadDir": True,
            "browser.shell.checkDefaultBrowser": False,
            "browser.startup.homepage_override.mstone": "ignore",
            "places.history.enabled": True,
            "privacy.sanitize.sanitizeOnShutdown": False,
            # Browser-only WebRTC IP leak protection (does not affect Neko host WebRTC server).
            "media.peerconnection.enabled": not disable_non_proxied_udp,
            "media.peerconnection.ice.default_address_only": True,
            "media.peerconnection.ice.no_host": True,
            "media.peerconnection.ice.proxy_only_if_behind_proxy": True,
            "media.peerconnection.ice.obfuscate_host_addresses": True,
        }
    )
    prefs.update(proxy_prefs)

    child_env = {
        k: v
        for k, v in env.items()
        if not k.startswith("CAMOU_CONFIG") and not k.startswith("CAMOU_PREFS")
    }
    child_env["DISPLAY"] = display
    child_env["TZ"] = timezone
    child_env.update(encode_chunked_json(config, "CAMOU_CONFIG_", ensure_ascii=False))
    child_env.update(encode_chunked_json(prefs, "CAMOU_PREFS_", ensure_ascii=True))

    fontconfig_file = build_fontconfig(platform, camoucat_dir=camoucat_dir, cache_dir=cache_dir)
    if fontconfig_file:
        child_env["FONTCONFIG_FILE"] = fontconfig_file

    argv = [
        str(binary_path),
        "--no-remote",
        "--profile",
        str(profile_dir),
        f"--display={display}",
        *extra_flags,
    ]
    return argv, child_env


def main():
    try:
        DEFAULT_PROFILE_DIR.mkdir(parents=True, exist_ok=True)
        DEFAULT_DOWNLOADS_DIR.mkdir(parents=True, exist_ok=True)
        argv, child_env = build_launch_spec(os.environ)
    except ValueError as error:
        print(f"neko-fingerprint-firefox-launch: {error}", file=sys.stderr)
        sys.exit(2)
    os.execve(argv[0], argv, child_env)


if __name__ == "__main__":
    main()
