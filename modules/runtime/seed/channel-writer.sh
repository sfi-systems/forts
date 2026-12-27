# shellcheck shell=bash
# The writer channel of the seed reader (modules/runtime/seed.nix): the
# baremetal platform's channel is the ssh session of `fort baremetal write` to the
# installer that boots the machine. The verb streams the image to the
# disk, mounts the written root and places the host key on it, in the
# same session, before the machine ever boots the image (cmd/fort/write.go;
# the decision of 2026-12-27 on forts#125). So at boot the channel carries
# nothing: the reader finds the key on the root and the unit's
# ConditionPathExists skips it. This function runs only when the key is
# NOT there, and all it can do is say what that means and fail, so the
# boot stops in the initrd with the message on the console — as it does
# on the other channels when they return no seed.
#
# No initrd modules, no close step: nothing is read, nothing is open.

sfi_seed_channel() {
  echo "sfi-seed: the writer channel carries no seed at boot: on a baremetal fort" >&2
  echo "sfi-seed: \`fort baremetal write\` places the key on the root before the first boot." >&2
  echo "sfi-seed: This root has none — the write did not reach its key step, or" >&2
  echo "sfi-seed: this is not the disk it wrote." >&2
  return 1
}
