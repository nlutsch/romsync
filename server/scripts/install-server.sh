#!/usr/bin/env bash
set -euo pipefail
umask 077

usage() {
    cat <<'EOF'
Usage: install-server.sh [--config FILE] [--non-interactive]

Build romsync-core in release mode, atomically install the executable, and
install or update its systemd service. Settings are saved in
server/deploy/install.local.env by default.
EOF
}

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
repo_root="$(cd "$script_dir/../.." && pwd -P)"
config_file="$repo_root/server/deploy/install.local.env"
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
for tool in go install systemctl getent useradd mktemp find chown chmod realpath; do
    command -v "$tool" >/dev/null || { echo "Missing prerequisite: $tool" >&2; exit 1; }
done

load_config() {
    [[ -f "$1" ]] || return 0
    while IFS='=' read -r key value; do
        [[ -n "$key" && "$key" != \#* ]] || continue
        case "$key" in
            SERVICE_USER) SERVICE_USER="$value" ;;
            BINARY_PATH) BINARY_PATH="$value" ;;
            CONFIG_DIR) CONFIG_DIR="$value" ;;
            ROM_DIR) ROM_DIR="$value" ;;
            METADATA_DIR) METADATA_DIR="$value" ;;
            SERVICE_NAME) SERVICE_NAME="$value" ;;
            *) echo "Unknown setting in $1: $key" >&2; exit 1 ;;
        esac
    done < "$1"
}

prompt() {
    local name="$1" prompt_text="$2" default="${3-}" reply
    if [[ "$non_interactive" == true ]]; then
        printf -v "$name" '%s' "$default"
        return
    fi
    read -r -p "$prompt_text [$default]: " reply
    printf -v "$name" '%s' "${reply:-$default}"
}

SERVICE_USER=romsync
BINARY_PATH=/usr/local/bin/romsync-core
CONFIG_DIR=/var/lib/romsync
ROM_DIR=/srv/romsync/roms
METADATA_DIR=
SERVICE_NAME=romsync
load_config "$config_file"

prompt SERVICE_USER 'System service user' "$SERVICE_USER"
prompt BINARY_PATH 'Installed executable path' "$BINARY_PATH"
prompt CONFIG_DIR 'Private configuration/state parent directory' "$CONFIG_DIR"
prompt ROM_DIR 'ROM library directory' "$ROM_DIR"
prompt METADATA_DIR 'Dedicated metadata directory ("-" uses ROM library/romsync-data)' "$METADATA_DIR"
[[ "$METADATA_DIR" != - ]] || METADATA_DIR=
prompt SERVICE_NAME 'Systemd service name (without .service)' "$SERVICE_NAME"

[[ "$SERVICE_USER" =~ ^[a-z_][a-z0-9_-]*$ ]] || { echo "Invalid system user: $SERVICE_USER" >&2; exit 1; }
[[ "$SERVICE_NAME" =~ ^[A-Za-z0-9_.@-]+$ ]] || { echo "Invalid service name: $SERVICE_NAME" >&2; exit 1; }
for path in "$BINARY_PATH" "$CONFIG_DIR" "$ROM_DIR"; do
    [[ "$path" == /* && "$path" != *[[:space:]]* ]] || {
        echo "Install paths must be absolute and contain no whitespace: $path" >&2
        exit 1
    }
done
if [[ -n "$METADATA_DIR" ]]; then
    [[ "$METADATA_DIR" == /* && "$METADATA_DIR" != *[[:space:]]* ]] || {
        echo 'Metadata path must be absolute and contain no whitespace.' >&2
        exit 1
    }
    [[ ! -L "$METADATA_DIR" ]] || {
        echo "Refusing to change permissions through symlink: $METADATA_DIR" >&2
        exit 1
    }
    METADATA_DIR="$(realpath -m "$METADATA_DIR")"
    canonical_rom="$(realpath -m "$ROM_DIR")"
    canonical_config="$(realpath -m "$CONFIG_DIR")"
    [[ "$METADATA_DIR" != / &&
        "$METADATA_DIR" != "$canonical_rom" && "$METADATA_DIR" != "$canonical_rom/"* &&
        "$canonical_rom" != "$METADATA_DIR/"* &&
        "$METADATA_DIR" != "$canonical_config" && "$canonical_config" != "$METADATA_DIR/"* ]] || {
        echo 'Use a dedicated metadata directory outside ROM storage, not a parent of configuration/state storage.' >&2
        exit 1
    }
    case "$METADATA_DIR" in
        /home|/home/*|/root|/root/*|/run/user|/run/user/*)
            echo 'The metadata directory must be accessible with ProtectHome=true.' >&2
            exit 1 ;;
    esac
fi
[[ "$CONFIG_DIR" != / && "$ROM_DIR" != / && "$BINARY_PATH" != / ]] || {
    echo 'Refusing to use the filesystem root as an install path.' >&2
    exit 1
}
for path in "$CONFIG_DIR" "$ROM_DIR"; do
    [[ "$path" != /home/* ]] || {
        echo "The service cannot access $path with ProtectHome=true; choose a path outside /home." >&2
        exit 1
    }
done

mkdir -p "$(dirname "$config_file")"
config_tmp="$(mktemp "${config_file}.tmp.XXXXXXXX")"
trap 'rm -f -- "$config_tmp"' EXIT
cat > "$config_tmp" <<EOF
SERVICE_USER=$SERVICE_USER
BINARY_PATH=$BINARY_PATH
CONFIG_DIR=$CONFIG_DIR
ROM_DIR=$ROM_DIR
METADATA_DIR=$METADATA_DIR
SERVICE_NAME=$SERVICE_NAME
EOF
chmod 600 "$config_tmp"
mv -f "$config_tmp" "$config_file"
trap - EXIT

if ! getent passwd "$SERVICE_USER" >/dev/null; then
    nologin_shell=/usr/bin/nologin
    [[ -x "$nologin_shell" ]] || nologin_shell=/usr/sbin/nologin
    [[ -x "$nologin_shell" ]] || { echo 'Cannot find a nologin shell.' >&2; exit 1; }
    useradd --system --home-dir "$CONFIG_DIR" --create-home \
        --shell "$nologin_shell" "$SERVICE_USER"
fi
service_group="$(id -gn "$SERVICE_USER")"
install -d -o "$SERVICE_USER" -g "$service_group" -m 0750 "$CONFIG_DIR" "$ROM_DIR"

repair_generated_permissions() {
    local generated_dir="${METADATA_DIR:-$ROM_DIR/romsync-data}"
    [[ ! -L "$generated_dir" ]] || {
        echo "Refusing to change permissions through symlink: $generated_dir" >&2
        return 1
    }
    install -d -o "$SERVICE_USER" -g "$service_group" -m 0750 "$generated_dir"
    echo "Repairing generated metadata permissions in $generated_dir..."
    find -P "$generated_dir" \
        \( -type d -exec chown -h -- "$SERVICE_USER:$service_group" {} + \
            -exec chmod u+rwx -- {} + \) -o \
        \( -type f -exec chown -h -- "$SERVICE_USER:$service_group" {} + \
            -exec chmod u+rw -- {} + \)
}
repair_generated_permissions

build_dir="$(mktemp -d)"
trap 'rm -rf -- "$build_dir"' EXIT
echo 'Building optimized server executable...'
(
    cd "$repo_root"
    go build -trimpath -ldflags='-s -w' \
        -o "$build_dir/romsync-core" ./server/cmd/romsync-core
)
install -d -m 0755 "$(dirname "$BINARY_PATH")"
install -o root -g root -m 0755 "$build_dir/romsync-core" \
    "$BINARY_PATH.new"
mv -f "$BINARY_PATH.new" "$BINARY_PATH"

unit_file="/etc/systemd/system/$SERVICE_NAME.service"
unit_tmp="$(mktemp "$unit_file.tmp.XXXXXXXX")"
cat > "$unit_tmp" <<EOF
[Unit]
Description=romsync server and admin dashboard
After=network.target

[Service]
Type=simple
User=$SERVICE_USER
Group=$service_group
UMask=0077
Environment=HOME=$CONFIG_DIR
WorkingDirectory=$CONFIG_DIR
ExecStart=$BINARY_PATH -config $CONFIG_DIR/romsync.json
Restart=on-failure
RestartSec=5
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=$CONFIG_DIR $ROM_DIR${METADATA_DIR:+ $METADATA_DIR}

[Install]
WantedBy=multi-user.target
EOF
install -o root -g root -m 0644 "$unit_tmp" "$unit_file"
rm -f "$unit_tmp"
systemctl daemon-reload
systemctl enable "$SERVICE_NAME.service"
if ! systemctl restart "$SERVICE_NAME.service" ||
    ! systemctl is-active --quiet "$SERVICE_NAME.service"; then
    echo "$SERVICE_NAME failed to start. Recent service logs follow:" >&2
    systemctl status "$SERVICE_NAME.service" --no-pager >&2 || true
    journalctl -u "$SERVICE_NAME.service" -n 50 --no-pager >&2 || true
    exit 1
fi

printf 'Installed: %s\nService: %s.service\nConfiguration: %s/romsync.json\n' \
    "$BINARY_PATH" "$SERVICE_NAME" "$CONFIG_DIR"
printf 'Complete first-run setup using the dashboard and choose ROM directory: %s\n' "$ROM_DIR"
printf 'In dashboard Settings, set Metadata directory to: %s\n' "${METADATA_DIR:-<blank>}"
