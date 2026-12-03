#!/bin/sh
set -eu

usage() {
    echo "Usage: $0 [--server host:port] [--name device-name] [--ca certificate.pem]"
    echo "Run on Batocera with Go and git installed. --server is required for first enrollment."
}

server=
name=
ca=
while [ "$#" -gt 0 ]; do
    case "$1" in
        --server|--name|--ca)
            option=$1
            if [ "$#" -lt 2 ] || [ -z "$2" ]; then
                echo "$option requires a value" >&2
                exit 1
            fi
            case "$option" in
                --server) server=$2 ;;
                --name) name=$2 ;;
                --ca) ca=$2 ;;
            esac
            shift 2
            ;;
        --help|-h) usage; exit 0 ;;
        *) echo "Unknown option: $1" >&2; usage >&2; exit 1 ;;
    esac
done

root=$(CDPATH= cd -- "$(dirname -- "$0")/../.." && pwd)
directory=/userdata/system/romsync-batocera
binary=$directory/romsync-batocera
config=$directory/client.json
service=/userdata/system/services/romsync

for command in go batocera-services start-stop-daemon; do
    if ! command -v "$command" >/dev/null 2>&1; then
        echo "Required command not found: $command" >&2
        exit 1
    fi
done
if [ ! -d /userdata/roms ]; then
    echo "Batocera ROM directory /userdata/roms was not found" >&2
    exit 1
fi
if [ ! -f "$config" ] && [ -z "$server" ]; then
    echo "--server is required for first enrollment" >&2
    exit 1
fi
if [ -e "$service" ] && ! grep -Fxq '# romsync Batocera service' "$service"; then
    echo "Refusing to overwrite an existing unrelated service: $service" >&2
    exit 1
fi
legacy=/userdata/system/custom.sh
if [ -f "$legacy" ] && grep -Fq "$binary" "$legacy"; then
    echo "Remove the old romsync launch line from $legacy before installing the service; preserve other commands." >&2
    exit 1
fi
legacy=/userdata/system/services/custom_service
if [ -f "$legacy" ] && grep -Fq "$binary" "$legacy" &&
    batocera-services list user | grep -Fxq 'custom_service;*'; then
    echo "Remove the old romsync launch line from $legacy before installing the service; preserve other commands." >&2
    echo "If custom_service contains only that line, disable it with: batocera-services disable custom_service" >&2
    exit 1
fi

mkdir -p "$directory" /userdata/system/services
temporary=$(mktemp "$directory/.romsync-build.XXXXXXXX")
trap 'rm -f "$temporary"' EXIT
trap 'exit 1' HUP INT TERM
(
    cd "$root"
    CGO_ENABLED=0 GOOS=linux GOARCH="$(go env GOHOSTARCH)" go build -ldflags="-s -w" -o "$temporary" ./clients/batocera/cmd/romsync-batocera
)
chmod 0755 "$temporary"

if [ ! -f "$config" ]; then
    set -- enroll -server "$server"
    if [ -n "$name" ]; then set -- "$@" -name "$name"; fi
    if [ -n "$ca" ]; then set -- "$@" -ca "$ca"; fi
    "$temporary" "$@"
else
    echo "Keeping existing device configuration and token in $config."
    if [ -n "$server$name$ca" ]; then
        echo "Existing configuration takes precedence; enrollment options were not applied."
    fi
fi

if [ -x "$binary" ]; then
    "$root/clients/batocera/romsync" stop
fi
mv -f "$temporary" "$binary"
install -m 0755 "$root/clients/batocera/romsync" "$service"
batocera-services enable romsync
if ! batocera-services list user | grep -Fxq 'romsync;*'; then
    echo "Failed to enable the romsync service; check Batocera service settings." >&2
    exit 1
fi
"$service" start
started=false
for attempt in 1 2 3 4 5; do
    if "$service" status >/dev/null 2>&1; then
        started=true
        break
    fi
    sleep 1
done
if [ "$started" != true ]; then
    echo "romsync did not start; check $directory/client.log" >&2
    exit 1
fi
echo "romsync is running"
echo "romsync service installed. Approve the device in the server dashboard if enrollment is new."
echo "Log: $directory/client.log"
