#!/usr/bin/env python3
"""Per-room launcher for adryfish/fingerprint-chromium inside Neko v3."""
import os
from pathlib import Path
import re
import secrets
import shlex
import sys

CHROME_BIN = "/opt/fingerprint-chromium/chrome"
DEFAULT_PROFILE_DIR = Path("/home/neko/profile")
SEED_FILENAME = ".fingerprint-seed"
AUTO_SEED_MIN = 100000
UINT32_MAX = 4294967295
SHM_MIN_BYTES = 256 * 1024 * 1024

ALLOWED_PLATFORMS = ("linux", "windows", "macos")
ALLOWED_BRANDS = ("Chrome", "Edge", "Opera", "Vivaldi")
DEFAULT_PLATFORM = "linux"
DEFAULT_BRAND = "Chrome"
DEFAULT_TIMEZONE = "Asia/Shanghai"
DEFAULT_LANG = "zh-CN"
DEFAULT_ACCEPT_LANG = "zh-CN,zh;q=0.9,en-US;q=0.8,en;q=0.7"

# fingerprint-chromium's built-in 006-gpu-info table covers Windows and macOS,
# leaving Linux unspoofed (which leaks SwiftShader in GPU-less containers).
# Use Chromium's built-in SpoofWebGLInfo feature deterministically by seed on Linux.
LINUX_WEBGL_PROFILES = (
    ("Google Inc. (Intel)", "ANGLE (Intel, Mesa Intel(R) UHD Graphics 630 (CFL GT2), OpenGL 4.6)"),
    ("Google Inc. (Intel)", "ANGLE (Intel, Mesa Intel(R) Xe Graphics (TGL GT2), OpenGL 4.6)"),
    ("Google Inc. (Intel)", "ANGLE (Intel, Mesa Intel(R) Iris(R) Xe Graphics (ADL GT2), OpenGL 4.6)"),
    ("Google Inc. (AMD)", "ANGLE (AMD, AMD Radeon Graphics (radeonsi, renoir, LLVM 19.1.7, DRM 3.59), OpenGL 4.6)"),
    ("Google Inc. (AMD)", "ANGLE (AMD, AMD Radeon RX 6600 (radeonsi, navi23, LLVM 19.1.7, DRM 3.59), OpenGL 4.6)"),
    ("Google Inc. (NVIDIA Corporation)", "ANGLE (NVIDIA Corporation, NVIDIA GeForce RTX 3060/PCIe/SSE2, OpenGL 4.6.0)"),
    ("Google Inc. (NVIDIA Corporation)", "ANGLE (NVIDIA Corporation, NVIDIA GeForce RTX 4060/PCIe/SSE2, OpenGL 4.6.0)"),
)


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
    """Strip HTTP ;q=... weights so navigator.languages stays clean while Chromium generates q-values."""
    codes = []
    for part in raw.split(","):
        code = part.split(";", 1)[0].strip()
        if code and code not in codes:
            codes.append(code)
    if not codes:
        raise ValueError(f"NEKO_FINGERPRINT_ACCEPT_LANG must contain at least one language tag, got {raw!r}")
    return ",".join(codes)


def _encode_feature_param(value):
    """Escape delimiters recognized by Chromium's FeatureList::ParseEnableFeatures."""
    return (
        value.replace("%", "%25")
        .replace(",", "%2C")
        .replace("/", "%2F")
        .replace(":", "%3A")
        .replace("<", "%3C")
    )


def linux_webgl_feature(seed):
    vendor, renderer = LINUX_WEBGL_PROFILES[seed % len(LINUX_WEBGL_PROFILES)]
    return (
        "SpoofWebGLInfo:"
        f"vendor/{_encode_feature_param(vendor)}/"
        f"renderer/{_encode_feature_param(renderer)}"
    )


def _gpu_spoofing_disabled(extra_flags):
    for i, flag in enumerate(extra_flags):
        if flag.startswith("--disable-spoofing="):
            parts = [p.strip().lower() for p in flag.split("=", 1)[1].split(",")]
            if "gpu" in parts:
                return True
        elif flag == "--disable-spoofing" and i + 1 < len(extra_flags):
            parts = [p.strip().lower() for p in extra_flags[i + 1].split(",")]
            if "gpu" in parts:
                return True
    return False


def _merge_enable_feature(argv, extra_flags, feature_spec):
    """Attach feature_spec without clobbering any user --enable-features flag in extra_flags."""
    merged = list(extra_flags)
    for i, flag in enumerate(merged):
        if flag.startswith("--enable-features="):
            existing = flag.split("=", 1)[1]
            if "SpoofWebGLInfo" in existing:
                return merged
            merged[i] = f"--enable-features={existing},{feature_spec}" if existing else f"--enable-features={feature_spec}"
            return merged
        if flag == "--enable-features" and i + 1 < len(merged):
            existing = merged[i + 1]
            if "SpoofWebGLInfo" in existing:
                return merged
            merged[i + 1] = f"{existing},{feature_spec}" if existing else feature_spec
            return merged
    argv.append(f"--enable-features={feature_spec}")
    return merged


def _write_seed_atomic(seed_path, seed):
    seed_path = Path(seed_path)
    seed_path.parent.mkdir(parents=True, exist_ok=True)
    tmp_path = seed_path.parent / f".fingerprint-seed.{os.getpid()}.{secrets.token_hex(6)}.tmp"
    fd = os.open(str(tmp_path), os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(f"{seed}\n")
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(str(tmp_path), str(seed_path))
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

    _write_seed_atomic(seed_path, seed)
    return seed


def shm_is_small(shm_path="/dev/shm", min_bytes=SHM_MIN_BYTES):
    try:
        stats = os.statvfs(shm_path)
    except OSError:
        return True
    return (stats.f_frsize * stats.f_bavail) < min_bytes


def build_command(env=None, profile_dir=DEFAULT_PROFILE_DIR, shm_small=None, rand_func=None):
    env = os.environ if env is None else env
    profile_dir = Path(profile_dir)

    display = env.get("DISPLAY", ":99.0").strip() or ":99.0"
    seed = resolve_seed(env, profile_dir=profile_dir, rand_func=rand_func)

    platform = env.get("NEKO_FINGERPRINT_PLATFORM", "").strip() or DEFAULT_PLATFORM
    if platform not in ALLOWED_PLATFORMS:
        raise ValueError(
            f"NEKO_FINGERPRINT_PLATFORM must be one of {', '.join(ALLOWED_PLATFORMS)}, got {platform!r}"
        )

    brand = env.get("NEKO_FINGERPRINT_BRAND", "").strip() or DEFAULT_BRAND
    if brand not in ALLOWED_BRANDS:
        raise ValueError(
            f"NEKO_FINGERPRINT_BRAND must be one of {', '.join(ALLOWED_BRANDS)}, got {brand!r}"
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
    lang = env.get("NEKO_FINGERPRINT_LANG", "").strip() or DEFAULT_LANG
    accept_lang_raw = env.get("NEKO_FINGERPRINT_ACCEPT_LANG", "").strip() or DEFAULT_ACCEPT_LANG
    accept_lang = normalize_accept_lang(accept_lang_raw)
    proxy_server = env.get("NEKO_PROXY_SERVER", "").strip()

    disable_udp_raw = env.get("NEKO_DISABLE_NON_PROXIED_UDP", "").strip()
    disable_non_proxied_udp = (
        parse_bool(disable_udp_raw, "NEKO_DISABLE_NON_PROXIED_UDP") if disable_udp_raw else True
    )

    extra_raw = env.get("NEKO_CHROMIUM_EXTRA_FLAGS", "").strip()
    extra_flags = shlex.split(extra_raw) if extra_raw else []

    if shm_small is None:
        shm_small = shm_is_small()

    argv = [
        CHROME_BIN,
        "--no-sandbox",
        "--window-position=0,0",
        f"--display={display}",
        f"--user-data-dir={profile_dir}",
        "--remote-debugging-address=127.0.0.1",
        "--remote-debugging-port=9222",
        "--no-first-run",
        "--no-default-browser-check",
        "--start-maximized",
        "--disable-blink-features=AutomationControlled",
        "--enable-unsafe-swiftshader",
        f"--fingerprint={seed}",
        f"--fingerprint-platform={platform}",
        f"--fingerprint-brand={brand}",
        f"--timezone={timezone}",
        f"--lang={lang}",
        f"--accept-lang={accept_lang}",
    ]

    if platform == "linux" and not _gpu_spoofing_disabled(extra_flags):
        extra_flags = _merge_enable_feature(argv, extra_flags, linux_webgl_feature(seed))

    if shm_small:
        argv.append("--disable-dev-shm-usage")
    if hardware_concurrency is not None:
        argv.append(f"--fingerprint-hardware-concurrency={hardware_concurrency}")
    if proxy_server:
        argv.append(f"--proxy-server={proxy_server}")
    if disable_non_proxied_udp:
        argv.append("--disable-non-proxied-udp")
    argv.extend(extra_flags)
    return argv


def main():
    try:
        argv = build_command(os.environ)
    except ValueError as error:
        print(f"neko-fingerprint-chromium-launch: {error}", file=sys.stderr)
        sys.exit(2)
    os.execv(argv[0], argv)


if __name__ == "__main__":
    main()
