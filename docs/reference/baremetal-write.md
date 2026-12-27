# fort baremetal write — the baremetal writer

```
fort baremetal write <host> <user@installer> [--image <path>] [--disk <dev>] [--yes]
```

`write` is what a `[baremetal]` host has where a provider host has
[`provision`](provision.md). A hypervisor or a cloud API takes a disk
image directly; hardware needs something running *on the machine* to put
the image on its disk. That something is the stock NixOS minimal ISO on
a USB stick, booted by a human with a throwaway root password — and this
verb, which drives it over ssh from the author's machine and does the
three things the runbook used to do by hand, in one session:

1. **Preflight.** The target disk exists on the installer, is a whole
   disk (not a partition), and nothing on it is mounted — the stick the
   installer booted from, or a system that is running, would be. The
   verb prints what is about to be overwritten (`lsblk`: size, model,
   the partitions and labels it carries now) and asks.
2. **The write.** The raw image [`fort image`](provision.md#the-image-is-a-provision-input-not-a-resource)
   built streams through the ssh session into `dd` on the disk, `conv=fsync`,
   progress on your terminal. Then the kernel re-reads the partition table
   and the verb waits (30 s at most) for udev to label the two partitions
   the raw-efi image carries: `ESP` and `nixos`.
3. **The key.** The `nixos` partition is mounted on the installer's
   tmpfs, and the host's ssh host key — the pair [`mint`](mint.md) wrote
   into `nixos/secrets/<host>.yaml` — lands on it as
   `/etc/ssh/ssh_host_ed25519_key` (0600) and `.pub` (0644), root's, as a
   tar stream over the same session. The verb reads back the modes and
   the fingerprint of what landed and refuses to call the run done unless
   both match the sops file. Then it unmounts.

Nothing is registered anywhere: no stack, no `Pulumi.<host>.yaml`, no
state PR. `git log` on the manifest is the provenance of the provision,
as [baremetal.md](baremetal.md) says.

## Step 3 is the platform's seed channel

Every fort's image carries no secret (#659). The host key that decrypts
the sops file arrives through a channel the platform provides, and the
systemd initrd places it on the root before activation
(`modules/runtime/seed.nix`, [the seed](provision.md#the-seed-the-host-key-arrives-through-the-platforms-channel)).
On Linode the channel is the Metadata service; in the lab it is a
NoCloud `cidata` volume; both hand the key to the host *at boot*.

On hardware the channel is **the writer's ssh session**: the key is on
the root before the machine ever boots the image, and the reader's
`ConditionPathExists` is the whole read — the journal of the first boot
says `sfi-seed: host key present on the root, nothing to do`. The
runtime module (`modules/runtime/baremetal.nix`) enables the reader on
the `writer` channel, whose channel function carries nothing and can
only fail: a root that `write` did not finish stops in the initrd with
the reader's message on the console, like a lab domain provisioned
without its volume, instead of activating with no secret and no wg0.

This is the decision of 2026-12-27 on forts#125, which retired the
design it replaced — a second USB stick carrying the same `cidata`
layout (#658). The reasons, for the record: the key travels once, over
ssh, from a sops read in memory to the target's filesystem, and nothing
holds it in plain text waiting for a wipe; the machine needs no second
stick and the initrd no USB wait; and it is what nixos-anywhere does
with `--extra-files`, so the shape is the community's. What the lab
still rehearses is the invariant that matters — the key is on the root
before activation, and the reader enforces it; the hop that puts it
there already differed between the two provider channels.

## Trust in the session

The installer's own ssh host key is new on every boot of the stick, so
there is nothing on your machine to verify it against. The verb does
not use your `known_hosts` — a stale entry for the installer's address
from the last machine must not refuse the run, and your file must not
learn a key that dies at the next reboot. It pins the key **for the
run**: a `known_hosts` of its own, `StrictHostKeyChecking=accept-new`,
and one ssh control connection (`ControlMaster`) every step reuses, so
the key the preflight accepted is the key the image and the host key
travel to. The fingerprint is printed after the preflight; compare it
with the installer's console (`ssh-keygen -lf
/etc/ssh/ssh_host_ed25519_key.pub` there) if the LAN is one you do not
trust. The control connection also means the throwaway password is
typed once.

## Flags

| flag | default | what |
|---|---|---|
| `--image <path>` | `~/.cache/forts/<host>-nixos.img` | the raw image `fort image <host>` left; must be a `*.img` (the raw-efi variant — a `.qcow2` or `.img.gz` is another platform's) |
| `--disk <dev>` | the manifest's `[baremetal] disk` | the disk as the installer names it (`/dev/nvme0n1`, `/dev/disk/by-id/…`); one of the two must name it |
| `--yes` | | write without the prompt — an agent, a script. Without a TTY and without `--yes` the verb stops before anything, as the apply verbs do |

## What it refuses, before the machine is touched

- a host that is not `[baremetal]` — a provider raises those; the
  message names `fort provision`;
- no image at the path, or an artifact of another kind;
- no disk in the manifest and no `--disk`;
- a sops file that lacks the host key pair — the message names `fort
  mint`. The key is read **first**, so a key that cannot be read stops
  the verb before the disk is, as provision reads the seed before the
  apply;
- a target disk that is not a block device, is a partition, or has a
  mounted filesystem (exit 3 / 4 from the preflight, with `lsblk` of
  the disk on stderr).

After the write it refuses to go on if the disk does not show an `ESP` +
`nixos` pair (the image was not the raw-efi one, or the write did not
finish), and it refuses to report success if the key on the disk is not
0600 root with the sops file's fingerprint.

## Needs

`ssh` — the operator's own client, from the host (`internal/tools`
declares it ambient: your config, your agent, your keys). The admin age
key and `sops`, as [`mint`](mint.md). On the installer: the NixOS
minimal ISO's own `lsblk`, `blockdev`, `udevadm`, `dd`, GNU `tar`,
`stat`, `ssh-keygen` — nothing is copied there.

## What is proven, and where

- The verb against a fake `ssh` on PATH (`cmd/fort/write_test.go`): the
  four steps in order over the pinned session, the image byte for byte
  through `dd`, the key archive through `tar`, `--disk` steering the
  target, and every refusal above.
- The key archive is the seed reader's output: the same two paths, the
  same modes, root's, the trailing newline sshd wants (`TestHostKeyTar`;
  `internal/seed`'s contract test is the reader's half).
- The runtime composes with the reader on the `writer` channel: CI
  evaluates `plain-metal-fort`, the fixture estate's `[baremetal]` host
  (`tests/estate`), against every supported channel.

What only the first machine proves: that the installer's kernel shows
the `nixos` label after the write without a reboot, that the dock NIC
comes up under it, and the write itself. sfi/estate-hub#100 (zenbook) is
that run.
