#!/bin/bash
# One-off: mount the CCTV drive (ext4, label "cctv") permanently at /srv/cctv,
# keep it out of USB autosuspend, and move recording to the tsvd@cam1 service.
# Run as your user; it asks for sudo where needed.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)

sudo mkdir -p /srv/cctv
if ! grep -q '^LABEL=cctv[[:space:]]' /etc/fstab; then
  sudo cp /etc/fstab /etc/fstab.bak-$(date +%Y%m%d-%H%M%S)
  echo 'LABEL=cctv  /srv/cctv  ext4  noatime,nofail,x-systemd.device-timeout=10s  0 2' | sudo tee -a /etc/fstab >/dev/null
fi
sudo install -m 644 "$here/50-cctv-drive.rules" /etc/udev/rules.d/50-cctv-drive.rules
sudo udevadm control --reload
sudo systemctl daemon-reload

# Stop the hand-started prototype and move the drive to its new home.
pkill -x tsvd && sleep 3 || true
if mountpoint -q /run/media/"$USER"/cctv; then
  udisksctl unmount -b /dev/disk/by-label/cctv
fi
mountpoint -q /srv/cctv || sudo mount /srv/cctv
# Apply the autosuspend rule now to the drive only (the rule covers replugs).
for d in /sys/bus/usb/devices/*; do
  if [ "$(cat "$d/idVendor" 2>/dev/null)" = 1058 ] && [ "$(cat "$d/idProduct" 2>/dev/null)" = 1078 ]; then
    echo on | sudo tee "$d/power/control" >/dev/null
  fi
done

# Point tsvctl at the new location.
sed -i 's|^set -gx TSV_ROOT .*|set -gx TSV_ROOT /srv/cctv/tsv|' ~/.config/fish/conf.d/tsv.fish 2>/dev/null || true
sed -i 's|^export TSV_ROOT=.*|export TSV_ROOT=/srv/cctv/tsv|' ~/.bashrc 2>/dev/null || true

mkdir -p ~/.config/systemd/user
ln -sf "$here/tsvd@.service" ~/.config/systemd/user/tsvd@.service
systemctl --user daemon-reload
systemctl --user enable --now tsvd@cam1
sleep 5
systemctl --user --no-pager status tsvd@cam1 | head -12
