#!/bin/bash
# Install just the reviewed, committed site into the service user's home.
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
test "$(git branch --show-current)" = site
test -z "$(git status --porcelain)"
revision=$(git rev-parse --verify HEAD)
dest="$HOME/.local/share/mnemosyne-site"
units="$HOME/.config/systemd/user"
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
git archive "$revision" public status.py deploy | tar x -C "$stage"
cd "$stage"
test "$(grep -c __SITE_REVISION__ public/sw.js)" = 1
sed -i "s/__SITE_REVISION__/$revision/" public/sw.js
printf '%s\n' "$revision" > REVISION
install -d -m 0700 "$dest" "$dest/public" "$dest/public/icons"
install -m 0600 status.py deploy/site.caddy "$dest/"
install -m 0600 public/icons/*.png "$dest/public/icons/"
for asset in public/*; do
    if [[ -f "$asset" && "$asset" != public/sw.js ]]; then
        install -m 0600 "$asset" "$dest/public/"
    fi
done
install -m 0600 public/sw.js "$dest/public/"
install -m 0600 deploy/mnemosyne-site.{socket,service} "$units/"
systemctl --user daemon-reload
systemd-analyze --user verify mnemosyne-site.socket mnemosyne-site.service
systemctl --user enable --now mnemosyne-site.socket
systemctl --user try-restart mnemosyne-site.service
curl --fail --max-time 8 --silent --show-error --unix-socket "$XDG_RUNTIME_DIR/mnemosyne-site.sock" \
    http://localhost/status.json | python3 -IB -c 'import json,sys; d=json.load(sys.stdin); assert set(d)=={"backup","service","state","asOf","next"}; print("Service",d["service"],"backup",d["state"])'
install -m 0600 REVISION "$dest/"
echo "Installed $revision. Verify the host import before reloading Caddy."
