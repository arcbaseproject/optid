#!/bin/sh
# Installs files only. It never enables or starts a service.
set -eu
cd "$(dirname "$0")"
DESTDIR=${DESTDIR:-}
bin=$DESTDIR/usr/local/bin

[ -x ./optid ] || { echo "build first: make" >&2; exit 1; }
if [ -z "$DESTDIR" ] && [ "$(id -u)" -ne 0 ]; then
	echo "run as root, or set DESTDIR" >&2
	exit 1
fi

install -d "$bin" "$DESTDIR/usr/local/sbin" "$DESTDIR/etc/optid" "$DESTDIR/usr/local/share/doc/optid"
install -m 0644 README.md "$DESTDIR/usr/local/share/doc/optid/"
install -m 0755 get.sh "$DESTDIR/usr/local/sbin/optid-update"
install -m 0755 uninstall.sh "$DESTDIR/usr/local/sbin/optid-uninstall"
if [ -e "$DESTDIR/etc/optid/config.json" ]; then
	echo "keeping existing /etc/optid/config.json"
else
	install -m 0644 config.json "$DESTDIR/etc/optid/config.json"
fi

if [ -d "$DESTDIR/etc/sv" ]; then
	install -d "$DESTDIR/etc/sv/optid/log" "$DESTDIR/etc/sv/optid-update"
	install -m 0755 contrib/runit/update/run "$DESTDIR/etc/sv/optid-update/run"
	ln -sfn /run/runit/supervise.optid-update "$DESTDIR/etc/sv/optid-update/supervise"
	install -m 0755 contrib/runit/run "$DESTDIR/etc/sv/optid/run"
	install -m 0755 contrib/runit/log/run "$DESTDIR/etc/sv/optid/log/run"
	# runsv writes here; Void keeps it on tmpfs.
	ln -sfn /run/runit/supervise.optid "$DESTDIR/etc/sv/optid/supervise"
	ln -sfn /run/runit/supervise.optid-log "$DESTDIR/etc/sv/optid/log/supervise"
	echo "to enable (runit):   ln -s /etc/sv/optid /var/service/"
elif [ -d "$DESTDIR/etc/systemd/system" ]; then
	install -m 0644 contrib/systemd/optid.service contrib/systemd/optid-update.service \
		contrib/systemd/optid-update.timer "$DESTDIR/etc/systemd/system/"
	echo "to enable (systemd): systemctl daemon-reload && systemctl enable --now optid"
else
	echo "no /etc/sv or /etc/systemd/system found; service files are in contrib/"
fi

# Last: the updater takes this file to mean that the install finished.
install -m 0755 optid "$bin/.optid.new"
mv -f "$bin/.optid.new" "$bin/optid" # atomic, works while the daemon runs
