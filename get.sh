#!/bin/sh
# Installs or updates Optid from GitHub. Installed as /usr/local/sbin/optid-update.
# A release is installed only if it is signed by the owner of this key.
set -eu

pubkey='-----BEGIN PUBLIC KEY-----
MCowBQYDK2VwAyEAH1PFujMljo5z0NuObhY935j590Vu1VERmCFPnlH2W6E=
-----END PUBLIC KEY-----'

die() { echo "optid: $*" >&2; exit 1; }

fetch() { curl -fsS --retry 3 --max-time 300 -o "$1" "$url/$1" || die "cannot download $url/$1"; }

main() {
	url=${OPTID_URL:-https://raw.githubusercontent.com/arcbaseproject/optid/main/dist}
	[ "$(id -u)" -eq 0 ] || die "run as root"
	[ "$(uname -sm)" = "Linux x86_64" ] || die "only x86_64 Linux is supported; build from source instead"
	for t in curl openssl tar gzip sha256sum flock; do
		command -v "$t" >/dev/null || die "please install $t"
	done

	install -d -m 0700 /var/cache/optid
	cd /var/cache/optid
	exec 9>lock
	flock -n 9 || die "another update is running"
	echo "$pubkey" >key
	fetch manifest
	fetch manifest.sig
	openssl pkeyutl -verify -pubin -inkey key -rawin -in manifest -sigfile manifest.sig >/dev/null 2>&1 ||
		die "bad release signature (or OpenSSL older than 3.0); nothing was changed"
	read -r new sum <manifest

	# Never downgrade: an old release has a valid signature too.
	have=
	[ ! -x /usr/local/bin/optid ] || have=$(/usr/local/bin/optid --version)
	have=${have#optid }
	if [ "$(printf '%s\n' "$have" "$new" | sort -V | tail -n 1)" = "$have" ]; then
		echo "optid $have is up to date"
		return
	fi

	fetch optid.tar.gz
	echo "$sum  optid.tar.gz" | sha256sum -c --status || die "bad checksum; nothing was changed"
	mkdir -p new
	tar -xzf optid.tar.gz -C new --no-same-owner
	[ "$(new/optid --version)" = "optid $new" ] || die "the new version does not run; nothing was changed"
	[ ! -e /etc/optid/config.json ] || new/optid config check >/dev/null ||
		die "optid $new rejects /etc/optid/config.json; nothing was changed"

	# Updates are turned on only by the first install, so that turning them off lasts.
	sh new/install.sh
	if [ -d /etc/sv ]; then
		[ -n "$have" ] || ln -sfn /etc/sv/optid-update /var/service/optid-update
		[ ! -e /var/service/optid ] || sv try-restart optid
	elif [ -d /run/systemd/system ]; then
		systemctl daemon-reload
		[ -n "$have" ] || systemctl enable --now optid-update.timer
		systemctl try-restart optid
	fi
	echo "optid $new installed"
}

main "$@" # last, so that a partial download of this script does nothing
