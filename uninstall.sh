#!/bin/sh
# Restores changed settings and removes optid's own files, by name and never
# recursively. Configuration, state and logs stay.
set -eu
[ "$(id -u)" -eq 0 ] || { echo "run as root" >&2; exit 1; }

if [ -L /var/service/optid ]; then
	sv down optid || true
	rm -f /var/service/optid
fi
if [ -e /etc/systemd/system/optid.service ]; then
	systemctl disable --now optid || true
fi
if [ -x /usr/local/bin/optid ]; then
	# Stops here on failure, keeping the binary that can undo the changes.
	/usr/local/bin/optid rollback
fi
rm -f /usr/local/bin/optid /etc/systemd/system/optid.service
rm -f /usr/local/share/doc/optid/README.md
rm -f /etc/sv/optid/run /etc/sv/optid/supervise /etc/sv/optid/log/run /etc/sv/optid/log/supervise
for d in /etc/sv/optid/log /etc/sv/optid /usr/local/share/doc/optid; do
	[ ! -d "$d" ] || rmdir "$d" || true
done
echo "kept: /etc/optid /var/lib/optid /var/log/optid"
