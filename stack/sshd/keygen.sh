#!/bin/sh
# Write the stack's throwaway keys and an ssh config naming the hop into the
# state volume, once. The paths in the config are the volume as the tools
# container mounts it.
set -eu
dir=/state/ssh
mkdir -p "$dir"
chmod 700 "$dir"
[ -f "$dir/id_ed25519" ] || ssh-keygen -q -t ed25519 -N '' -C siphon-stack -f "$dir/id_ed25519"
[ -f "$dir/ssh_host_ed25519_key" ] || ssh-keygen -q -t ed25519 -N '' -C siphon-stack-host -f "$dir/ssh_host_ed25519_key"
printf 'remote %s\n' "$(cut -d' ' -f1,2 "$dir/ssh_host_ed25519_key.pub")" > "$dir/known_hosts"
cat > "$dir/config" <<CONFIG
Host siphon-remote
  HostName remote
  Port 22
  User tunnel
  IdentityFile /state/ssh/id_ed25519
  IdentitiesOnly yes
  UserKnownHostsFile /state/ssh/known_hosts
  StrictHostKeyChecking yes
CONFIG
