#!/bin/sh
# Restores changed settings and removes optid's own files, by name and never
# recursively. Configuration, state and logs stay.
set -eu
[ "$(id -u)" -eq 0 ] || { echo "run as root" >&2; exit 1; }

for s in optid-update optid; do
	if [ -L "/var/service/$s" ]; then
		sv down "$s" || true
		rm -f "/var/service/$s"
	fi
done
if [ -e /etc/systemd/system/optid.service ]; then
	systemctl disable --now optid-update.timer || true
	systemctl disable --now optid || true
fi
if [ -x /usr/local/bin/optid ]; then
	# Stops here on failure, keeping the binary that can undo the changes.
	/usr/local/bin/optid rollback
fi
rm -f /usr/local/bin/optid /usr/local/sbin/optid-update /usr/local/sbin/optid-uninstall
rm -f /etc/systemd/system/optid.service /etc/systemd/system/optid-update.service /etc/systemd/system/optid-update.timer
rm -f /usr/local/share/doc/optid/README.md
rm -f /etc/sv/optid-update/run /etc/sv/optid-update/supervise
rm -f /etc/sv/optid/run /etc/sv/optid/supervise /etc/sv/optid/log/run /etc/sv/optid/log/supervise
for d in /etc/sv/optid-update /etc/sv/optid/log /etc/sv/optid /usr/local/share/doc/optid; do
	[ ! -d "$d" ] || rmdir "$d" || true
done
echo "kept: /etc/optid /var/lib/optid /var/log/optid /var/cache/optid"
