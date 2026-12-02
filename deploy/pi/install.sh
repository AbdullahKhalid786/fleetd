#!/bin/sh
# Install the fleet-* scripts on the Pi as root-owned, root-only-writable files in /usr/local/sbin.
# Run from the agent host:  sh deploy/pi/install.sh pi-01     (asks for the Pi user's sudo password once)
# The scripts must be root-owned: sudoers lets `fleet` run /usr/local/sbin/fleet-* as root without a
# password, so anyone able to edit them would be root.
set -e
host=${1:-pi-01}
dir=$(dirname "$0")
for f in "$dir"/fleet-*; do
  scp -q "$f" "$host:/tmp/$(basename "$f")"
done
ssh -t -o BatchMode=no "$host" 'for f in /tmp/fleet-*; do sudo install -o root -g root -m 0755 "$f" /usr/local/sbin/ && rm "$f"; done; ls -l /usr/local/sbin'
