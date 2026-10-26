#!/usr/bin/env bash
# Obtain and renew the Let's Encrypt IP-address certificate for the public
# endpoint, and install the TLS reverse-proxy configuration.
#
#   sudo ./deploy/nginx/issue-cert.sh <public-ip>
#
# Why an IP certificate and not a self-signed one: clients in this ecosystem
# refuse untrusted certificates (Claude Code rejects plain http:// for
# non-loopback hosts and has no flag to skip TLS verification). A self-signed
# certificate would therefore be unusable without disabling the client's safety
# check, which is exactly the check that protects the API key.
#
# Why this needs no domain: Let's Encrypt has issued certificates for IP
# addresses since January 2026. Two constraints follow, and both are handled
# here:
#
#   1. IP certificates must use the "shortlived" profile — 6 days, not 90.
#      Automation is therefore mandatory, not optional. certbot's systemd timer
#      runs twice a day and this script installs a deploy-hook to reload nginx,
#      so a 6-day certificate is renewed without anyone noticing.
#   2. Only http-01 and tls-alpn-01 validation are allowed for IPs (dns-01 needs
#      DNS, which an address does not have). Hence the webroot on port 80, which
#      nginx must keep serving even after TLS is in place.
#
# Requires certbot >= 5.4 (the --ip-address flag with --webroot). Ubuntu 24.04
# ships 2.9, so this expects the snap install: `snap install certbot --classic`.

set -euo pipefail

IP=${1:-}
if [[ -z "$IP" ]]; then
  echo "usage: sudo $0 <public-ip>" >&2
  exit 1
fi

SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
NGINX_AVAIL=/etc/nginx/sites-available
NGINX_ENABLED=/etc/nginx/sites-enabled
ACME_ROOT=/var/www/acme
CERTBOT=${CERTBOT:-$(command -v certbot || echo /snap/bin/certbot)}

echo "==> preflight"
if [[ ! -x "$CERTBOT" ]]; then
  echo "certbot not found. Install a version >= 5.4 first:" >&2
  echo "  sudo snap install certbot --classic" >&2
  exit 1
fi
certbot_version=$("$CERTBOT" --version 2>&1 | grep -oE '[0-9]+\.[0-9]+' | head -1)
echo "    certbot $certbot_version at $CERTBOT"
if [[ -n "$certbot_version" ]] && [[ "$(printf '%s\n5.4\n' "$certbot_version" | sort -V | head -1)" != "5.4" ]]; then
  echo "    certbot >= 5.4 is required for IP certificates with --webroot" >&2
  exit 1
fi
if ! command -v nginx >/dev/null; then
  echo "    nginx is not installed" >&2
  exit 1
fi
curl -sf -m 10 "http://$IP/healthz" >/dev/null 2>&1 \
  || echo "    note: the gateway does not answer on $IP yet (expected before the proxy exists)"

echo "==> acme webroot"
install -d -m 0755 "$ACME_ROOT/.well-known/acme-challenge"

echo "==> bootstrap config (HTTP only, so http-01 can be answered)"
install -m 0644 "$SRC/bootstrap.conf" "$NGINX_AVAIL/llm-api-gateway.conf"
ln -sf "$NGINX_AVAIL/llm-api-gateway.conf" "$NGINX_ENABLED/llm-api-gateway.conf"
rm -f "$NGINX_ENABLED/default"
nginx -t
systemctl reload nginx

echo "==> staging certificate (validates the whole flow without rate-limit risk)"
# Staging first on purpose: a failed production attempt burns one of Let's
# Encrypt's five failed-validations-per-account-per-hour, and a misconfigured
# webroot is the most likely failure here.
"$CERTBOT" certonly --non-interactive --agree-tos \
  --register-unsafely-without-email \
  --preferred-profile shortlived \
  --webroot --webroot-path "$ACME_ROOT" \
  --ip-address "$IP" \
  --cert-name "$IP" \
  --deploy-hook "systemctl reload nginx" \
  --staging

if [[ ! -f "/etc/letsencrypt/live/$IP/fullchain.pem" ]]; then
  echo "staging did not produce a certificate; stopping before production" >&2
  exit 1
fi

echo "==> production certificate (6-day, auto-renewed by certbot's timer)"
"$CERTBOT" certonly --non-interactive --agree-tos \
  --register-unsafely-without-email \
  --preferred-profile shortlived \
  --webroot --webroot-path "$ACME_ROOT" \
  --ip-address "$IP" \
  --cert-name "$IP" \
  --deploy-hook "systemctl reload nginx" \
  --force-renewal

echo "==> live config"
# The certificate is issued but not wired up: the live configuration serves
# plain HTTP on purpose. The block needed to enable TLS lives in
# tls-server-block.conf, so enabling it is a copy-paste rather than a rebuild, and
# the ACME challenge location stays in place either way so renewal keeps working.
install -m 0644 "$SRC/llm-api-gateway.conf" "$NGINX_AVAIL/llm-api-gateway.conf"
nginx -t
systemctl reload nginx

echo
echo "installed. current state:"
echo "  serving    http://<ip>/v1   (HTTP only, no TLS)"
echo "  certificate on disk: /etc/letsencrypt/live/$IP/  (valid 6 days, not in use)"
echo
echo "to enable TLS (see tls-server-block.conf):"
echo "  1. append its server{} block to $NGINX_AVAIL/llm-api-gateway.conf"
echo "  2. make the :80 server redirect instead of proxying:"
echo "       location / { return 301 https://\$host\$request_uri; }"
echo "  then: sudo nginx -t && sudo systemctl reload nginx"
echo
echo "checks:"
echo "  curl -sS http://$IP/healthz"
echo "  sudo certbot renew --dry-run"
echo
echo "the certificate expires 6 days out. While it is unused the certbot timer"
echo "keeps renewing it, which is harmless; stop it with:"
echo "  sudo systemctl disable --now snap.certbot.renew.timer"
