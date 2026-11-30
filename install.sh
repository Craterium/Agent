#!/bin/sh
# Craterium agent installer for Linux (amd64, arm64) with systemd.
#
#   sudo sh install.sh --panel https://panel.example.com --token crtn_...
#
# What it does, in order:
#   1. finds the release (latest, or --version), downloads the archive for this
#      machine and checksums.txt from GitHub, and refuses to continue unless the
#      archive's sha256 matches. If cosign is installed, it also checks that
#      checksums.txt was signed by this repository's release workflow.
#   2. installs the binary to /usr/local/bin/craterium-agent
#   3. creates the system user craterium-agent (no login shell, home = data folder)
#   4. creates the data folder (/var/lib/craterium-agent, 0750, owned by that user)
#   5. writes /etc/craterium-agent/config.toml (0640, root:craterium-agent: the
#      agent can read it but not change it, nobody else can read it)
#   6. installs, enables and (re)starts the systemd unit craterium-agent.service
#
# Running it again upgrades the agent and keeps the config; --panel and --token
# replace just those keys. Running servers keep running during an upgrade.
# It never adds the agent's user to the docker group (see the note at the end).
#
# Options:
#   --panel URL         the panel's URL (https; http only for a panel on this machine)
#   --token TOKEN       the node token from the panel (crtn_...)
#   --token-file FILE   read the token from FILE instead (keeps it out of `ps` and shell history)
#   --version VERSION   release to install, e.g. 1.2.0 (default: latest)
#   --data-dir DIR      data folder (default: /var/lib/craterium-agent)
#   --no-start          install and enable the service, but do not start or restart it
#   --uninstall         stop and remove the service and the binary (keeps config, data and user)
#   -h, --help          show this help

set -eu

REPO=Craterium/Agent
# Where releases are downloaded from. Overridable only to test this script
# against a local copy of a release; the cosign check still requires the
# signature of github.com/Craterium/Agent's release workflow.
RELEASES=${CRATERIUM_AGENT_RELEASES_URL:-https://github.com/$REPO/releases}

NAME=craterium-agent
USER_NAME=craterium-agent
BIN=/usr/local/bin/craterium-agent
DOC_DIR=/usr/local/share/doc/craterium-agent
CONF_DIR=/etc/craterium-agent
CONF=$CONF_DIR/config.toml
UNIT=/etc/systemd/system/craterium-agent.service
DROPIN_DIR=/etc/systemd/system/craterium-agent.service.d
DROPIN=$DROPIN_DIR/data-dir.conf
DEFAULT_DATA_DIR=/var/lib/craterium-agent

PANEL=
TOKEN=
TOKEN_FILE=
VERSION=latest
DATA_DIR=
NO_START=0
UNINSTALL=0

say() { printf '%s\n' "$*"; }
step() { printf '==> %s\n' "$*"; }
die() {
	printf 'install.sh: %s\n' "$*" >&2
	exit 1
}

usage() {
	# the comment block at the top of this file, without the leading "# "
	sed -n '2,/^$/s/^# \{0,1\}//p' "$0" 2>/dev/null ||
		say "usage: sudo sh install.sh --panel URL --token TOKEN [--version V] [--data-dir DIR] [--no-start] | --uninstall"
}

# ---- arguments ----

need_value() {
	[ "$2" -ge 2 ] || die "$1 needs a value"
}

while [ $# -gt 0 ]; do
	case $1 in
	--panel) need_value "$1" $#; PANEL=$2; shift 2 ;;
	--panel=*) PANEL=${1#*=}; shift ;;
	--token) need_value "$1" $#; TOKEN=$2; shift 2 ;;
	--token=*) TOKEN=${1#*=}; shift ;;
	--token-file) need_value "$1" $#; TOKEN_FILE=$2; shift 2 ;;
	--token-file=*) TOKEN_FILE=${1#*=}; shift ;;
	--version) need_value "$1" $#; VERSION=$2; shift 2 ;;
	--version=*) VERSION=${1#*=}; shift ;;
	--data-dir) need_value "$1" $#; DATA_DIR=$2; shift 2 ;;
	--data-dir=*) DATA_DIR=${1#*=}; shift ;;
	--no-start) NO_START=1; shift ;;
	--uninstall) UNINSTALL=1; shift ;;
	-h | --help) usage; exit 0 ;;
	*) die "unknown option: $1 (see --help)" ;;
	esac
done

# ---- checks ----

[ "$(id -u)" -eq 0 ] || die "run it as root: sudo sh install.sh ..."

have() { command -v "$1" >/dev/null 2>&1; }

if [ -d /run/systemd/system ] && have systemctl; then
	SYSTEMD=1
else
	SYSTEMD=0
fi

# matches "$1" against an extended regular expression
matches() { printf '%s\n' "$1" | grep -Eq "$2"; }

# config_value KEY: the value of a top-level string key in the existing config (empty if not set)
config_value() {
	[ -f "$CONF" ] || return 0
	awk -v key="$1" '
		/^[[:space:]]*\[/ { exit }
		$0 ~ "^[[:space:]]*" key "[[:space:]]*=" {
			v = $0
			sub(/^[^=]*=[[:space:]]*"/, "", v)
			sub(/".*$/, "", v)
			print v
			exit
		}' "$CONF"
}

OLD_DATA_DIR=$(config_value data_dir)
if [ -z "$DATA_DIR" ]; then
	DATA_DIR=${OLD_DATA_DIR:-$DEFAULT_DATA_DIR}
	DATA_DIR_GIVEN=0
else
	DATA_DIR=${DATA_DIR%/}
	DATA_DIR_GIVEN=1
fi
# no spaces or quotes: the path goes into the config and a systemd drop-in
matches "$DATA_DIR" '^/[A-Za-z0-9._/-]*[A-Za-z0-9._-]$' ||
	die "--data-dir must be an absolute path of letters, digits and ._-/ (got: $DATA_DIR)"
case $DATA_DIR in
/bin | /boot | /dev | /etc | /home | /lib | /lib64 | /proc | /root | /run | /sbin | /srv | /sys | /tmp | /usr | /var | /var/lib | /opt)
	die "--data-dir must be a folder of its own, not $DATA_DIR" ;;
esac

# ---- uninstall ----

if [ "$UNINSTALL" -eq 1 ]; then
	if [ "$SYSTEMD" -eq 1 ]; then
		step "Stopping and disabling $NAME.service"
		systemctl disable --now "$NAME.service" >/dev/null 2>&1 || true
	fi
	step "Removing the service and the binary"
	rm -f "$UNIT" "$DROPIN"
	rmdir "$DROPIN_DIR" 2>/dev/null || true
	[ "$SYSTEMD" -eq 1 ] && systemctl daemon-reload
	rm -f "$BIN"
	rm -rf "$DOC_DIR"
	say ""
	say "The agent is removed. Kept: $CONF (contains the node token), $DATA_DIR (all servers and worlds) and the user $USER_NAME."
	if pgrep -u "$USER_NAME" >/dev/null 2>&1; then
		say ""
		say "Native servers are still running (they outlive the agent). Stop them with:"
		say "  sudo pkill -u $USER_NAME"
	fi
	say ""
	say "To remove everything, delete the node in the panel, then:"
	say "  sudo pkill -u $USER_NAME"
	say "  docker rm -f \$(docker ps -aq --filter label=app.craterium.server)   # Docker servers, if any"
	say "  sudo userdel $USER_NAME"
	say "  sudo rm -rf $CONF_DIR $DATA_DIR   # deletes every server and world on this node"
	exit 0
fi

# ---- install: inputs ----

[ "$(uname -s)" = Linux ] || die "this installer is for Linux; for other systems download an archive from https://github.com/$REPO/releases"
case $(uname -m) in
x86_64 | amd64) ARCH=amd64 ;;
aarch64 | arm64) ARCH=arm64 ;;
*) die "unsupported CPU architecture $(uname -m): release binaries exist for amd64 and arm64 only (build from source: https://github.com/$REPO)" ;;
esac

for c in curl tar gzip awk grep sed mktemp; do
	have "$c" || die "$c is required"
done
if have sha256sum; then
	sha256() { sha256sum "$1" | awk '{print $1}'; }
elif have shasum; then
	sha256() { shasum -a 256 "$1" | awk '{print $1}'; }
elif have openssl; then
	sha256() { openssl dgst -sha256 -r "$1" | awk '{print $1}'; }
else
	die "sha256sum, shasum or openssl is required to verify the download"
fi

if [ -n "$TOKEN_FILE" ]; then
	[ -z "$TOKEN" ] || die "use either --token or --token-file"
	[ -r "$TOKEN_FILE" ] || die "cannot read $TOKEN_FILE"
	TOKEN=$(tr -d ' \t\r\n' <"$TOKEN_FILE")
fi
if [ -n "$TOKEN" ]; then
	# the token itself is never printed
	matches "$TOKEN" '^crtn_[A-Za-z0-9_-]+$' || die "the token must be the node token from the panel (crtn_...)"
fi
if [ -n "$PANEL" ]; then
	PANEL=${PANEL%/}
	matches "$PANEL" '^https?://[][A-Za-z0-9.:_~%-]+(/[A-Za-z0-9._~%/-]*)?$' ||
		die "--panel must be the panel's URL, e.g. https://panel.example.com (got: $PANEL)"
	case $PANEL in
	http://*)
		host=${PANEL#http://}
		host=${host%%/*}
		case $host in
		localhost | localhost:* | 127.0.0.1 | 127.0.0.1:* | '[::1]' | '[::1]:'*) ;;
		*) die "--panel must use https (http only for a panel on this machine): the token and all game traffic would cross the network in clear text" ;;
		esac
		;;
	esac
fi
if [ ! -f "$CONF" ] && { [ -z "$PANEL" ] || [ -z "$TOKEN" ]; }; then
	die "first install: --panel and --token (or --token-file) are required"
fi

# ---- download and verify ----

case $RELEASES in
https://*) PROTO='=https' ;;
*) PROTO='=http,https' ;; # local test copy only
esac
fetch() { curl -fsSL --proto "$PROTO" --retry 3 -o "$2" "$1"; }

if [ "$VERSION" = latest ]; then
	step "Finding the latest release"
	# GitHub answers /releases/latest with a redirect to /releases/tag/<tag>
	url=$(curl -fsS --proto "$PROTO" --retry 3 -o /dev/null -w '%{redirect_url}' "$RELEASES/latest") ||
		die "cannot reach $RELEASES/latest"
	case $url in
	*/tag/*) TAG=${url##*/tag/} ;;
	*) die "no release found at $RELEASES" ;;
	esac
else
	TAG=v${VERSION#v}
fi
matches "$TAG" '^v[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9.+-]+)?$' || die "not a release version: $TAG"
VER=${TAG#v}
ARCHIVE=${NAME}_${VER}_linux_${ARCH}.tar.gz

TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
trap 'exit 1' HUP INT TERM

step "Downloading $NAME $TAG for linux/$ARCH"
fetch "$RELEASES/download/$TAG/$ARCHIVE" "$TMP/$ARCHIVE" || die "download failed: $RELEASES/download/$TAG/$ARCHIVE"
fetch "$RELEASES/download/$TAG/checksums.txt" "$TMP/checksums.txt" || die "download failed: checksums.txt"

if have cosign; then
	step "Verifying the signature of checksums.txt (cosign)"
	fetch "$RELEASES/download/$TAG/checksums.txt.sigstore.json" "$TMP/checksums.txt.sigstore.json" ||
		die "download failed: checksums.txt.sigstore.json"
	# keyless: the certificate must name this repository's release workflow at this tag
	if ! out=$(cosign verify-blob "$TMP/checksums.txt" \
		--bundle "$TMP/checksums.txt.sigstore.json" \
		--certificate-identity "https://github.com/$REPO/.github/workflows/release.yml@refs/tags/$TAG" \
		--certificate-oidc-issuer https://token.actions.githubusercontent.com 2>&1); then
		printf '%s\n' "$out" >&2
		die "the signature of checksums.txt does not verify (needs cosign 2.4 or newer): not installing"
	fi
	say "    signed by github.com/$REPO release workflow, $TAG"
else
	say "    cosign is not installed: checking the sha256 only (install cosign to also verify the signature)"
fi

step "Verifying the sha256 of $ARCHIVE"
want=$(awk -v f="$ARCHIVE" '$2 == f || $2 == "*" f { print $1; exit }' "$TMP/checksums.txt")
[ -n "$want" ] || die "$ARCHIVE is not listed in checksums.txt"
got=$(sha256 "$TMP/$ARCHIVE")
[ "$got" = "$want" ] || die "sha256 mismatch for $ARCHIVE (expected $want, got $got): not installing"

mkdir "$TMP/x"
tar -xzf "$TMP/$ARCHIVE" -C "$TMP/x"
[ -f "$TMP/x/$NAME" ] || die "$ARCHIVE has no $NAME binary"
[ -f "$TMP/x/packaging/$NAME.service" ] || die "$ARCHIVE has no packaging/$NAME.service"
chmod 0755 "$TMP/x/$NAME"
"$TMP/x/$NAME" -version >/dev/null || die "the downloaded binary does not run on this machine"

# ---- install ----

step "Installing $BIN"
mkdir -p "$(dirname "$BIN")"
cp "$TMP/x/$NAME" "$BIN.new"
chown root:root "$BIN.new"
chmod 0755 "$BIN.new"
mv -f "$BIN.new" "$BIN" # atomic: a running agent keeps its old file until it restarts
mkdir -p "$DOC_DIR"
for f in LICENSE README.md THIRD_PARTY_NOTICES.txt; do
	if [ -f "$TMP/x/$f" ]; then
		cp "$TMP/x/$f" "$DOC_DIR/$f"
		chmod 0644 "$DOC_DIR/$f"
	fi
done

if ! id -u "$USER_NAME" >/dev/null 2>&1; then
	step "Creating the system user $USER_NAME"
	nologin=$(command -v nologin 2>/dev/null || true)
	for p in /usr/sbin/nologin /sbin/nologin /bin/false; do
		[ -n "$nologin" ] && break
		[ -x "$p" ] && nologin=$p
	done
	if have useradd; then
		useradd --system --user-group --home-dir "$DATA_DIR" --no-create-home \
			--shell "$nologin" --comment "Craterium agent" "$USER_NAME"
	elif have adduser && have addgroup; then # BusyBox
		addgroup -S "$USER_NAME"
		adduser -S -D -H -h "$DATA_DIR" -s "$nologin" -G "$USER_NAME" -g "Craterium agent" "$USER_NAME"
	else
		die "useradd or adduser is required to create the user $USER_NAME"
	fi
fi
[ "$(id -gn "$USER_NAME")" = "$USER_NAME" ] ||
	die "the user $USER_NAME exists but its primary group is not $USER_NAME"

if [ "$DATA_DIR_GIVEN" -eq 1 ] && [ -n "$OLD_DATA_DIR" ] && [ "$OLD_DATA_DIR" != "$DATA_DIR" ]; then
	say "    note: data_dir changes from $OLD_DATA_DIR to $DATA_DIR; servers in the old folder are not moved"
fi
step "Preparing $DATA_DIR"
mkdir -p "$DATA_DIR"
# only the folder itself: what is inside belongs to the servers (Docker servers use other UIDs)
chown "$USER_NAME:$USER_NAME" "$DATA_DIR"
chmod 0750 "$DATA_DIR"

# set_keys FILE: writes FILE with panel_url, token and data_dir set to $PANEL,
# $TOKEN and $DATA_DIR where those are non-empty, keeping everything else of the
# current config. Values come through the environment, never the command line.
set_keys() {
	K_PANEL=$PANEL K_TOKEN=$TOKEN K_DATA=$1 awk '
		BEGIN {
			want["panel_url"] = ENVIRON["K_PANEL"]
			want["token"] = ENVIRON["K_TOKEN"]
			want["data_dir"] = ENVIRON["K_DATA"]
			n = split("panel_url token data_dir", order, " ")
			top = 1
		}
		# keys before the first [table] are top-level; new ones go before it
		top && /^[[:space:]]*\[/ {
			flush()
			top = 0
		}
		top {
			for (k in want) {
				if (want[k] != "" && $0 ~ "^[[:space:]]*" k "[[:space:]]*=") {
					print k " = \"" want[k] "\""
					done[k] = 1
					next
				}
			}
		}
		{ print }
		END { if (top) flush() }
		function flush(   i, k) {
			for (i = 1; i <= n; i++) {
				k = order[i]
				if (want[k] != "" && !done[k]) {
					print k " = \"" want[k] "\""
					done[k] = 1
				}
			}
		}' "$2"
}

step "Writing $CONF"
mkdir -p "$CONF_DIR"
chown "root:$USER_NAME" "$CONF_DIR"
chmod 0750 "$CONF_DIR"
(
	umask 077
	if [ -f "$CONF" ]; then
		if [ "$DATA_DIR_GIVEN" -eq 1 ]; then
			set_keys "$DATA_DIR" "$CONF" >"$CONF.new"
		else
			set_keys "" "$CONF" >"$CONF.new"
		fi
	else
		{
			say "# Craterium agent configuration, written by install.sh. All keys:"
			say "# https://github.com/$REPO#configuration (or $DOC_DIR/README.md)."
			say "# Every key can also be set as CRATERIUM_AGENT_<KEY> in the environment."
		} >"$TMP/empty.toml"
		set_keys "$DATA_DIR" "$TMP/empty.toml" >"$CONF.new"
	fi
)
# readable by the agent (group), writable by root only: neither the agent nor a
# plugin of a native server can point the agent at another panel
chown "root:$USER_NAME" "$CONF.new"
chmod 0640 "$CONF.new"
mv -f "$CONF.new" "$CONF"
if [ -n "$PANEL" ] || [ -n "$TOKEN" ]; then
	say "    panel_url$([ -n "$TOKEN" ] && printf ' and token') set"
else
	say "    kept the existing config"
fi

if [ "$SYSTEMD" -eq 1 ]; then
	step "Installing $NAME.service"
	cp "$TMP/x/packaging/$NAME.service" "$UNIT.new"
	chmod 0644 "$UNIT.new"
	mv -f "$UNIT.new" "$UNIT"
	if [ "$DATA_DIR" != "$DEFAULT_DATA_DIR" ]; then
		# the unit's sandbox only lets the agent write to the default data folder
		mkdir -p "$DROPIN_DIR"
		{
			say "# written by install.sh for --data-dir $DATA_DIR"
			say "[Service]"
			say "ReadWritePaths="
			say "ReadWritePaths=$DATA_DIR /tmp /var/tmp"
		} >"$DROPIN"
		chmod 0644 "$DROPIN"
	else
		rm -f "$DROPIN"
		rmdir "$DROPIN_DIR" 2>/dev/null || true
	fi
	systemctl daemon-reload
	systemctl enable "$NAME.service" >/dev/null 2>&1
	if [ "$NO_START" -eq 1 ]; then
		if systemctl is-active --quiet "$NAME.service"; then
			say "    not restarted (--no-start): the running agent uses the old binary and config until: sudo systemctl restart $NAME"
		else
			say "    enabled, not started (--no-start). Start it with: sudo systemctl start $NAME"
		fi
	else
		if systemctl is-active --quiet "$NAME.service"; then
			step "Restarting $NAME (running servers keep running)"
			systemctl restart "$NAME.service"
		else
			step "Starting $NAME"
			systemctl start "$NAME.service"
		fi
		sleep 3
		if ! systemctl is-active --quiet "$NAME.service"; then
			journalctl -u "$NAME.service" -n 20 --no-pager >&2 2>/dev/null || true
			die "$NAME did not stay running; see: journalctl -u $NAME"
		fi
	fi
else
	say ""
	say "systemd was not found: the service is not installed. Run the agent with your init system as user $USER_NAME:"
	say "  $BIN -config $CONF"
fi

say ""
say "Installed $NAME $("$BIN" -version)."
[ "$SYSTEMD" -eq 1 ] && say "Logs: journalctl -u $NAME -f"

if have docker || [ -S /var/run/docker.sock ]; then
	if ! id -nG "$USER_NAME" | tr ' ' '\n' | grep -qx docker; then
		say ""
		say "Docker is installed, but the agent cannot use it: $USER_NAME is not in the docker group."
		say "To run Docker servers on this node, opt in with:"
		say "  sudo usermod -aG docker $USER_NAME && sudo systemctl restart $NAME"
		say "Access to the Docker socket is root on this node. Native servers run as $USER_NAME too,"
		say "so with this a plugin of a native server could take over the host. Do it only if this"
		say "node runs Docker servers, and prefer Docker servers over native ones."
	fi
fi
