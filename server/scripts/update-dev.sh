#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
repo_root="$(cd "$script_dir/../.." && pwd -P)"
service=romsync-dev.service
binary=/usr/local/bin/romsync-core-dev

systemctl cat "$service" >/dev/null || {
    echo "Development service $service is not installed." >&2
    exit 1
}

build="$(mktemp)"
installed=
cleanup() {
    rm -f -- "$build"
    if [[ -n "$installed" ]]; then sudo -A rm -f -- "$installed"; fi
}
trap cleanup EXIT

echo 'Building development server...'
(
    cd "$repo_root"
    go build -trimpath -ldflags='-s -w' -o "$build" ./server/cmd/romsync-core
)
installed="$(sudo -A mktemp "${binary}.XXXXXXXX")"
sudo -A install -o root -g root -m 0755 "$build" "$installed"
sudo -A mv -f -- "$installed" "$binary"
installed=
sudo -A systemctl restart "$service"
if ! systemctl is-active --quiet "$service"; then
    echo "$service failed to start; inspect its journal for details." >&2
    exit 1
fi
echo "Updated $service."
