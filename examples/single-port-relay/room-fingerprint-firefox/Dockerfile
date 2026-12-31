# syntax=docker/dockerfile:1.7-labs
# Optional anti-detect Neko v3 room image based on daijro/camoucat (Firefox).
# Upstream Neko core, UI, X11/Openbox, WebRTC, audio, CMD, and HEALTHCHECK stay intact.
FROM ghcr.io/m1k1o/neko/firefox:3.2.0@sha256:140328f67f2e52a3bd32a142068a07630366941a9c5b3d082c31c77fc5c29276

ARG CAMOUCAT_VERSION=v159.0-beta.54
ARG CAMOUCAT_ASSET=camoucat-159.0-beta.54-lin.x86_64.zip
ARG CAMOUCAT_URL=https://github.com/daijro/camoucat/releases/download/v159.0-beta.54/camoucat-159.0-beta.54-lin.x86_64.zip
ARG CAMOUCAT_SHA256=120c0be0073fb6918fd4af8b0c643cc43454146e39546c59b9b2ae41881e4336
ARG CAMOUCORE_VERSION=0.11.1

USER root
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \
    apt-get update && \
    apt-get install -y --no-install-recommends \
      unzip \
      python3-venv \
      x11-utils && \
    test -x /usr/bin/unzip

RUN --mount=type=cache,target=/root/.cache/pip,sharing=locked \
    python3 -m venv /opt/camoucat-venv && \
    /opt/camoucat-venv/bin/pip install --no-cache-dir "camoucore==${CAMOUCORE_VERSION}" && \
    /opt/camoucat-venv/bin/python3 -c "from camoucore.browserforge_model import ensure_browserforge_data; ensure_browserforge_data()" && \
    chmod -R a+rX /opt/camoucat-venv

RUN set -eu; \
    tmp_zip="/var/tmp/${CAMOUCAT_ASSET}"; \
    curl -fsSL --retry 5 --retry-all-errors --retry-delay 3 -o "${tmp_zip}" "${CAMOUCAT_URL}"; \
    printf '%s  %s\n' "${CAMOUCAT_SHA256}" "${tmp_zip}" | sha256sum -c -; \
    rm -rf /opt/camoucat; \
    mkdir -p /opt/camoucat; \
    unzip -q "${tmp_zip}" -d /opt/camoucat; \
    rm -f "${tmp_zip}"; \
    chmod -R a+rX /opt/camoucat; \
    test -x /opt/camoucat/camoucat-bin; \
    missing="$(LD_LIBRARY_PATH=/opt/camoucat ldd /opt/camoucat/camoucat-bin | awk '/not found/ {print}')"; \
    if [ -n "${missing}" ]; then \
      printf 'Missing shared libraries for camoucat:\n%s\n' "${missing}" >&2; \
      exit 1; \
    fi

COPY launch.py /usr/local/bin/neko-fingerprint-firefox-launch
COPY enable.py /tmp/neko-enable-fingerprint-firefox.py
RUN chmod 0755 /usr/local/bin/neko-fingerprint-firefox-launch && \
    python3 /tmp/neko-enable-fingerprint-firefox.py && \
    rm /tmp/neko-enable-fingerprint-firefox.py && \
    install -d -m 0700 -o neko -g neko /home/neko/profile /home/neko/Downloads /home/neko/.camoucat /home/neko/.cache /home/neko/.cache/fontconfig /home/neko/.cache/camoucat
# No CDP relay or EXPOSE: Firefox/Camoucat room serves Neko WebRTC/HTTP only.
# CMD, healthcheck, API label, Neko binary, and frontend remain upstream.
