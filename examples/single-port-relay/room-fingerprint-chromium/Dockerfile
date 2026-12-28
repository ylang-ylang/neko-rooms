# syntax=docker/dockerfile:1.7-labs
# Optional anti-detect Neko v3 room image based on adryfish/fingerprint-chromium.
# Upstream Neko core, UI, X11/Openbox, WebRTC, audio, CMD, and HEALTHCHECK stay intact.
FROM ghcr.io/m1k1o/neko/chromium:3.2.0@sha256:270face8b8111e639744fb7bcdbbf0deed227900bb89d58b2f8adfc12af8c41e

ARG FINGERPRINT_CHROMIUM_VERSION=158.0.8127.107
ARG FINGERPRINT_CHROMIUM_ASSET=ungoogled-chromium-158.0.8127.107-1-x86_64_linux.tar.xz
ARG FINGERPRINT_CHROMIUM_URL=https://github.com/adryfish/fingerprint-chromium/releases/download/158.0.8127.107/ungoogled-chromium-158.0.8127.107-1-x86_64_linux.tar.xz
ARG FINGERPRINT_CHROMIUM_SHA256=c2a1f0aae7e04b66a9e3603275399a15c56fc701658fd9a563e0e075c8050963

USER root
RUN --mount=type=cache,target=/var/cache/apt,sharing=locked \
    --mount=type=cache,target=/var/lib/apt/lists,sharing=locked \
    apt-get update && \
    apt-get install -y --no-install-recommends \
      socat \
      xz-utils \
      fonts-liberation \
      fonts-dejavu-core \
      fonts-wqy-zenhei && \
    test -x /usr/bin/socat && \
    fc-cache -f

RUN set -eu; \
    tmp_tar="/tmp/${FINGERPRINT_CHROMIUM_ASSET}"; \
    curl -fsSL --retry 3 -o "${tmp_tar}" "${FINGERPRINT_CHROMIUM_URL}"; \
    printf '%s  %s\n' "${FINGERPRINT_CHROMIUM_SHA256}" "${tmp_tar}" | sha256sum -c -; \
    rm -rf /opt/fingerprint-chromium; \
    mkdir -p /opt/fingerprint-chromium; \
    tar -xJf "${tmp_tar}" --strip-components=1 -C /opt/fingerprint-chromium; \
    rm -f "${tmp_tar}"; \
    test -x /opt/fingerprint-chromium/chrome; \
    missing="$(ldd /opt/fingerprint-chromium/chrome | awk '/not found/ {print}')"; \
    if [ -n "${missing}" ]; then \
      printf 'Missing shared libraries for fingerprint-chromium:\n%s\n' "${missing}" >&2; \
      exit 1; \
    fi

COPY launch.py /usr/local/bin/neko-fingerprint-chromium-launch
COPY enable.py /tmp/neko-enable-fingerprint-chromium.py
RUN chmod 0755 /usr/local/bin/neko-fingerprint-chromium-launch && \
    python3 /tmp/neko-enable-fingerprint-chromium.py && \
    rm /tmp/neko-enable-fingerprint-chromium.py && \
    install -d -m 0700 -o neko -g neko /home/neko/profile
COPY relay.conf /etc/neko/supervisord/cdp-relay.conf
# No EXPOSE or host publishing: only Manager's private bridge may reach :9223.
# CMD, healthcheck, API label, Neko binary, and frontend remain upstream.
