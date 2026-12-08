#!/usr/bin/env bash
set -euo pipefail
umask 077

usage() {
    cat <<'EOF'
Usage: configure-nginx.sh [--config FILE] [--non-interactive]

Configure Nginx reverse proxies and obtain Let's Encrypt certificates with
Certbot. Settings are saved in server/deploy/nginx.local.env by default.
EOF
}

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
repo_root="$(cd "$script_dir/../.." && pwd -P)"
config_file="$repo_root/server/deploy/nginx.local.env"
non_interactive=false

while (($#)); do
    case "$1" in
        --config)
            (($# >= 2)) || { usage >&2; exit 1; }
            config_file="$2"
            shift 2
            ;;
        --non-interactive) non_interactive=true; shift ;;
        --help) usage; exit 0 ;;
        *) usage >&2; exit 1 ;;
    esac
done

[[ "$config_file" == /* ]] || config_file="$PWD/$config_file"
[[ "$EUID" -eq 0 ]] || { echo 'Run this script as root (or with sudo).' >&2; exit 1; }
[[ "$(uname -s)" == Linux ]] || { echo 'This installer requires Linux.' >&2; exit 1; }
for tool in nginx certbot systemctl install mkdir mktemp curl; do
    command -v "$tool" >/dev/null || { echo "Missing prerequisite: $tool" >&2; exit 1; }
done

load_config() {
    [[ -f "$1" ]] || return 0
    while IFS='=' read -r key value; do
        [[ -n "$key" && "$key" != \#* ]] || continue
        case "$key" in
            DASHBOARD_DOMAIN) DASHBOARD_DOMAIN="$value" ;;
            GRPC_DOMAIN) GRPC_DOMAIN="$value" ;;
            CERTBOT_EMAIL) CERTBOT_EMAIL="$value" ;;
            WEB_UPSTREAM) WEB_UPSTREAM="$value" ;;
            GRPC_UPSTREAM) GRPC_UPSTREAM="$value" ;;
            SITE_FILE) SITE_FILE="$value" ;;
            ENABLED_LINK) ENABLED_LINK="$value" ;;
            *) echo "Unknown setting in $1: $key" >&2; exit 1 ;;
        esac
    done < "$1"
}

prompt() {
    local name="$1" prompt_text="$2" default="${3-}" reply
    if [[ "$non_interactive" == true ]]; then
        [[ -n "$default" ]] || { echo "Missing required setting: $name" >&2; exit 1; }
        printf -v "$name" '%s' "$default"
        return
    fi
    read -r -p "$prompt_text [$default]: " reply
    printf -v "$name" '%s' "${reply:-$default}"
}

DASHBOARD_DOMAIN=
GRPC_DOMAIN=
CERTBOT_EMAIL=
WEB_UPSTREAM=127.0.0.1:18777
GRPC_UPSTREAM=127.0.0.1:7777
if [[ -d /etc/nginx/sites-available ]]; then
    SITE_FILE=/etc/nginx/sites-available/romsync.conf
    ENABLED_LINK=/etc/nginx/sites-enabled/romsync.conf
else
    SITE_FILE=/etc/nginx/conf.d/romsync.conf
    ENABLED_LINK=
fi
load_config "$config_file"

prompt DASHBOARD_DOMAIN 'Dashboard domain' "${DASHBOARD_DOMAIN:-romsync.example.com}"
prompt GRPC_DOMAIN 'gRPC domain' "${GRPC_DOMAIN:-grpc.$DASHBOARD_DOMAIN}"
prompt CERTBOT_EMAIL 'Certificate renewal email' "$CERTBOT_EMAIL"
prompt WEB_UPSTREAM 'Dashboard upstream' "$WEB_UPSTREAM"
prompt GRPC_UPSTREAM 'gRPC upstream' "$GRPC_UPSTREAM"
prompt SITE_FILE 'Nginx site configuration path' "$SITE_FILE"
prompt ENABLED_LINK 'Nginx enabled symlink (enter - for none)' "${ENABLED_LINK:--}"
[[ "$ENABLED_LINK" != - ]] || ENABLED_LINK=

domain_pattern='^([[:alnum:]]([[:alnum:]-]{0,61}[[:alnum:]])?\.)+[[:alpha:]][[:alnum:]-]{1,62}$'
[[ "$DASHBOARD_DOMAIN" =~ $domain_pattern ]] || { echo "Invalid dashboard domain: $DASHBOARD_DOMAIN" >&2; exit 1; }
[[ "$GRPC_DOMAIN" =~ $domain_pattern ]] || { echo "Invalid gRPC domain: $GRPC_DOMAIN" >&2; exit 1; }
[[ "$CERTBOT_EMAIL" == *@*.* ]] || { echo "Invalid certificate email: $CERTBOT_EMAIL" >&2; exit 1; }
upstream_pattern='^[[:alnum:]._-]+:[0-9]{1,5}$'
[[ "$WEB_UPSTREAM" =~ $upstream_pattern ]] || { echo "Invalid dashboard upstream: $WEB_UPSTREAM" >&2; exit 1; }
[[ "$GRPC_UPSTREAM" =~ $upstream_pattern ]] || { echo "Invalid gRPC upstream: $GRPC_UPSTREAM" >&2; exit 1; }
for path in "$SITE_FILE" "$ENABLED_LINK"; do
    [[ -z "$path" || ( "$path" == /* && "$path" != *[[:space:]]* ) ]] || {
        echo "Nginx paths must be absolute and contain no whitespace: $path" >&2
        exit 1
    }
done

mkdir -p "$(dirname "$config_file")" "$(dirname "$SITE_FILE")"
config_tmp="$(mktemp "${config_file}.tmp.XXXXXXXX")"
trap 'rm -f -- "$config_tmp"' EXIT
cat > "$config_tmp" <<EOF
DASHBOARD_DOMAIN=$DASHBOARD_DOMAIN
GRPC_DOMAIN=$GRPC_DOMAIN
CERTBOT_EMAIL=$CERTBOT_EMAIL
WEB_UPSTREAM=$WEB_UPSTREAM
GRPC_UPSTREAM=$GRPC_UPSTREAM
SITE_FILE=$SITE_FILE
ENABLED_LINK=$ENABLED_LINK
EOF
chmod 600 "$config_tmp"
mv -f "$config_tmp" "$config_file"
trap - EXIT

webroot=/var/www/certbot
install -d -o root -g root -m 0755 \
    /var/www "$webroot" "$webroot/.well-known" "$webroot/.well-known/acme-challenge"
site_tmp="$(mktemp "${SITE_FILE}.tmp.XXXXXXXX")"
trap 'rm -f -- "$site_tmp"' EXIT
cat > "$site_tmp" <<EOF
server {
    listen 80;
    server_name $DASHBOARD_DOMAIN $GRPC_DOMAIN;

    location /.well-known/acme-challenge/ {
        root $webroot;
    }

    location / {
        return 301 https://\$host\$request_uri;
    }
}
EOF
install -o root -g root -m 0644 "$site_tmp" "$SITE_FILE"
if [[ -n "$ENABLED_LINK" ]]; then
    mkdir -p "$(dirname "$ENABLED_LINK")"
    ln -sfn "$SITE_FILE" "$ENABLED_LINK"
fi
nginx -t
systemctl reload nginx

probe_token="romsync-nginx-probe-$$"
probe_file="$webroot/.well-known/acme-challenge/$probe_token"
printf '%s' "$probe_token" > "$probe_file"
chmod 0644 "$probe_file"
for domain in "$DASHBOARD_DOMAIN" "$GRPC_DOMAIN"; do
    if ! response="$(curl --fail --silent --show-error --noproxy '*' \
        -H "Host: $domain" \
        "http://127.0.0.1/.well-known/acme-challenge/$probe_token")" ||
        [[ "$response" != "$probe_token" ]]; then
        rm -f "$probe_file"
        echo "Nginx did not serve the ACME challenge correctly for $domain." >&2
        exit 1
    fi
done
rm -f "$probe_file"

cert_args=(--non-interactive --agree-tos --keep-until-expiring
    --email "$CERTBOT_EMAIL" --webroot -w "$webroot"
    -d "$DASHBOARD_DOMAIN")
if [[ "$GRPC_DOMAIN" != "$DASHBOARD_DOMAIN" ]]; then
    cert_args+=(-d "$GRPC_DOMAIN")
fi
(umask 022; certbot certonly "${cert_args[@]}")

cert_dir="/etc/letsencrypt/live/$DASHBOARD_DOMAIN"
[[ -f "$cert_dir/fullchain.pem" && -f "$cert_dir/privkey.pem" ]] || {
    echo "Expected certificate files were not created under $cert_dir." >&2
    exit 1
}

cat > "$site_tmp" <<EOF
limit_req_zone \$binary_remote_addr zone=romsync_enrollment:10m rate=2r/m;

server {
    listen 80;
    server_name $DASHBOARD_DOMAIN $GRPC_DOMAIN;

    location /.well-known/acme-challenge/ {
        root $webroot;
    }

    location / {
        return 301 https://\$host\$request_uri;
    }
}

server {
    listen 443 ssl;
    server_name $DASHBOARD_DOMAIN;

    ssl_certificate $cert_dir/fullchain.pem;
    ssl_certificate_key $cert_dir/privkey.pem;
    ssl_protocols TLSv1.2 TLSv1.3;

    location / {
        client_max_body_size 2g;
        client_body_timeout 120s;
        proxy_pass http://$WEB_UPSTREAM;
        proxy_set_header Host \$http_host;
        proxy_set_header X-Forwarded-For \$remote_addr;
        proxy_set_header X-Forwarded-Proto \$scheme;
        proxy_request_buffering off;
        proxy_read_timeout 1800s;
        proxy_send_timeout 1800s;
    }
}

server {
    listen 443 ssl;
    http2 on;
    server_name $GRPC_DOMAIN;

    ssl_certificate $cert_dir/fullchain.pem;
    ssl_certificate_key $cert_dir/privkey.pem;
    ssl_protocols TLSv1.2 TLSv1.3;

    client_max_body_size 65m;
    client_body_timeout 120s;

    location = /romsync.v1.RomSync/RegisterDevice {
        limit_req zone=romsync_enrollment burst=5 nodelay;
        grpc_pass grpc://$GRPC_UPSTREAM;
    }

    location / {
        grpc_pass grpc://$GRPC_UPSTREAM;
        grpc_read_timeout 24h;
        grpc_send_timeout 120s;
        grpc_set_header Authorization \$http_authorization;
    }
}
EOF
install -o root -g root -m 0644 "$site_tmp" "$SITE_FILE"
rm -f "$site_tmp"
trap - EXIT
nginx -t
systemctl reload nginx

printf 'Nginx configured successfully.\nDashboard: https://%s\nDevice gRPC: %s\nSaved settings: %s\n' \
    "$DASHBOARD_DOMAIN" "$GRPC_DOMAIN" "$config_file"
