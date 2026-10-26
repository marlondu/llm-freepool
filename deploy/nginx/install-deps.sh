#!/usr/bin/env bash
# Install the reverse-proxy dependencies: nginx and a certbot new enough for
# Let's Encrypt IP-address certificates.
#
#   sudo ./deploy/nginx/install-deps.sh
#
# Why certbot comes from snap rather than apt: Ubuntu 24.04 ships certbot 2.9,
# and IP certificates need >= 5.4 (the --ip-address flag together with
# --webroot, which is how you validate an address that has no DNS). Installing
# the apt version would fail at flag parsing, long after it looked installed.
# nginx is installed with --no-install-recommends so it does not pull in that
# same old certbot alongside the snap one and leave two ACME clients fighting
# over /etc/letsencrypt.

set -euo pipefail

export DEBIAN_FRONTEND=noninteractive

echo "==> apt update"
apt-get update -qq

echo "==> nginx"
if ! command -v nginx >/dev/null; then
  apt-get install -y --no-install-recommends nginx
else
  echo "    already installed: $(nginx -v 2>&1)"
fi

echo "==> certbot (snap)"
CERTBOT=/snap/bin/certbot
if [[ ! -x "$CERTBOT" ]]; then
  snap install certbot --classic
else
  echo "    already installed"
fi
snap refresh certbot 2>/dev/null || true

version=$("$CERTBOT" --version 2>&1 | grep -oE '[0-9]+\.[0-9]+' | head -1)
echo "    certbot $version"
need=5.4
if [[ -n "$version" ]] && [[ "$(printf '%s\n%s\n' "$version" "$need" | sort -V | head -1)" != "$need" ]]; then
  echo "certbot $version is too old; $need or newer is required for IP certificates" >&2
  exit 1
fi

echo
echo "dependencies ready. next:"
echo "  sudo ./deploy/nginx/issue-cert.sh <public-ip>"
