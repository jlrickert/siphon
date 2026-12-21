#!/bin/sh
# The keys are in a volume mounted read-only; sshd insists on its own
# ownership and modes, so copy them into place first.
set -eu
install -m 600 /state/ssh/ssh_host_ed25519_key /etc/ssh/ssh_host_ed25519_key
install -d -m 700 -o tunnel -g tunnel /home/tunnel/.ssh
install -m 600 -o tunnel -g tunnel /state/ssh/id_ed25519.pub /home/tunnel/.ssh/authorized_keys
exec /usr/sbin/sshd -D -e
