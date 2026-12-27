# A fort on hardware — `[baremetal]`

```toml
[baremetal]
ip = "10.0.0.6"                # the static LAN address baked into the image
mac = "f8:ce:72:02:05:07"      # the NIC it goes on (optional — see below)
disk = "/dev/nvme0n1"          # the disk fort baremetal write writes (--disk overrides)
```

A physical machine on the lab LAN is a fort like any other: the same
hardened profile, flux, the mesh, the same verbs. What differs is who
raises it. A VM's image is handed to a hypervisor or a cloud API;
hardware needs something running *on the machine* to put the image on
its disk. That something is the stock NixOS minimal ISO on a USB stick,
booted by you, and [`fort baremetal write`](baremetal-write.md), which drives it over ssh:
the image to the disk, then the host key onto the written root, in one
session. Everything else in the verb sequence is unchanged, and `fort
provision` / `preview` / `destroy` know the host has no backend rather
than pretending it has one.

## What the image knows about the machine: nothing

The point of an image is that it boots anywhere. The four facts a
hand-generated `hardware.nix` carries each have a hardware-neutral answer,
and `modules/runtime/baremetal.nix` gives them:

| `hardware.nix` fact | what it is for | the image's answer |
|---|---|---|
| `fileSystems."/"` / `"/boot"` by UUID | mounting the right disk | **by label** (`nixos`, `ESP`) — written by the image build, identical on every disk it is written to |
| `boot.initrd.availableKernelModules = [ nvme xhci_pci thunderbolt … ]` | reaching the root disk from the initrd | `hardware.enableAllHardware` — the installer ISO's own profile: every storage controller, plus the redistributable firmware |
| `boot.kernelModules = [ kvm-amd ]`, `hardware.cpu.amd.updateMicrocode` | virtualization, microcode | both vendors' microcode; the kernel applies the one that matches |
| BIOS vs UEFI, the boot disk | where the bootloader goes | **UEFI**: the upstream `raw-efi` variant — GPT, an ESP, systemd-boot on the ESP's *fallback path* (`\EFI\BOOT\BOOTX64.EFI`), so any UEFI firmware boots it with no boot entry registered. A BIOS-only box is #287's hybrid image, not built until one exists |

So `scaffold` and `mint` need nothing beyond the table. The image is
fatter than a VM's (the all-hardware initrd and the firmware bundle);
that is the price of not knowing the box; the numbers are at the end of
this page.

## What a fort on hardware does that a VM does not: never sleep

A VM has no lid and no suspend button. A machine has both, and a laptop
with its lid closed is the most common first fort on hardware. logind's
default on a lid close is suspend, which takes k3s, the mesh and the
runners down with it (sfi/estate-hub#131). The runtime module closes
every path to sleep, not only the lid:

| the path | the line | what it does |
|---|---|---|
| the lid, on battery / on power / docked | `services.logind.settings.Login.HandleLidSwitch*` = `ignore` | logind does nothing on the lid switch |
| `systemctl suspend`, the suspend key, idle actions | `systemd.sleep.settings.Sleep.Allow*` = `no` | sleep.conf refuses every sleep verb at the source |

Every line is `mkDefault`: a box that is not a fort around the clock sets
its own policy in its host file and wins. On a box with no lid the lines
are no-ops.

### Where a hardware edge case goes

The lid is the first of a kind, and the module's header carries the test
for the next one. A line goes in `modules/runtime/baremetal.nix` when it
is what **every** fort on hardware needs *and* it is correct, or a
harmless miss, on **every** machine the image might be written to — the
microcode for both vendors, the all-hardware initrd, the lid. A fact that
needs a per-box value (the NIC, the disk) goes in the `[baremetal]` table
once a verb reads it, and not before. A quirk nothing reads stays in the
host file, which `scaffold` never overwrites: that is the designed home
for the residue that is this box's alone. A machine class — laptop,
workstation — gets no module or option of its own until two such facts
share it.

## The NIC: match by MAC, not by name

A lab VM's LAN block matches `en*` — right for a machine with exactly
one wired NIC. On hardware the interface name is often not a fact:
zenbook's NIC is a USB adapter in a Thunderbolt dock, and its name
(`enp116s0f4u1u1`) encodes the PCI bus of the dock's USB controller and
the port path below it — it changes whenever the dock moves ports. And
`en*` would claim any second adapter too.

`mac` fixes both: scaffold renders `matchConfig.MACAddress` instead of
the name glob. Read it off the box once with `ip link` (the burned-in
address; the kernel's `altname enx<mac>` is the same fact spelled
differently). Leave `mac` unset on a box with one onboard NIC and the
`en*` match is what you get.

## The verbs

```
forts/<host>.toml ← [baremetal] ip, mac, disk; fort check --all
fort scaffold <host>  ← runtime/baremetal.nix, the LAN block by MAC
fort mint <host>      ← keys, sops rules, mesh peer, deploy key, canary
a layer's verbs over the tree  ← as for any fort (docs/layers.md)
                              → PR → merge
fort image <host>             ← nix build ./nixos#<host>-baremetal, no secret inside
                                 → ~/.cache/forts/<host>-nixos.img
boot the NixOS minimal ISO on the machine, set a root password
fort baremetal write <host> root@<installer>   ← dd over ssh, then the host key on the written root
reboot                        ← the ordinary first boot: the key is already on the root
fort check <host>             ← flux reconciles; the host rebuilds itself from main
```

`fort provision <host>` refuses a `[baremetal]` host by name — there is
no backend and no stack; it names `fort baremetal write`. `fort preview --all`
lists it as `SKIP` so the walk is visibly complete. At retirement,
`fort dismantle` is the same PR as for any fort; `fort destroy <host>
--no-stack` then revokes the identity mint registered (the deploy key)
with the same merged-main gate, skipping the pulumi steps — the machine
itself is powered off and its disk wiped by hand.

## The host key: the writer channel

The image carries no host key, on this variant as on every other
(#659): the key travels apart from the image, through a channel the
platform provides, and the initrd places it before activation
([provision.md](provision.md#the-seed-the-host-key-arrives-through-the-platforms-channel)).
On hardware the channel is `fort baremetal write`'s own ssh session: step 3 of the
verb mounts the written root and places the pair `fort mint` wrote, so
the key is there before the machine ever boots the image, and the
initrd's reader finds it and does nothing (`sfi-seed: host key present
on the root, nothing to do` in the first boot's journal). The runtime
module enables the reader on this `writer` channel, which carries
nothing at boot and can only fail: a root the write did not finish
stops in the initrd with the message on the console, instead of
activating with no secret — no sops, no wg0, no flux — and limping.

This replaced the two-stick design of #658 (the same `cidata` layout on
a second USB stick) on 2026-12-27 (forts#125): the key travels once,
over ssh, with no plain-text copy on a removable medium waiting for a
wipe. [baremetal-write.md](baremetal-write.md) has the full argument.

## Writing the image — the runbook

**Before the machine is touched**: if it is being *re-provisioned* (an
existing host becoming a fort), everything on its disk is gone at step 3.
Its data must already be somewhere else and verified there. For zenbook that
is the gitea interim's hop one (#338); the write happens only after the
interim has served through the name.

1. **The stick.** Any NixOS minimal ISO of a recent release
   (`nixos-minimal-*-x86_64-linux.iso`); `dd` it to a USB stick. The
   ISO's kernel carries every driver the image's does, so a box the ISO
   boots is a box the image boots.
2. **Boot it.** UEFI boot from the stick (the firmware's one-time boot
   menu). Plug in ethernet: the installer DHCPs every NIC it finds, and
   all it needs is a route to your machine. `ip -br addr` to see it came
   up, and `passwd` to set a throwaway root password — the installer's
   sshd accepts it.
3. **Write.** From the estate checkout on your machine:
   ```
   fort baremetal write <host> root@<installer's DHCP address>
   ```
   The verb shows the disk it is about to overwrite (`lsblk` of the
   manifest's `disk`; `--disk` if the installer names it otherwise) and
   the installer's host key fingerprint, and asks. Then `dd` with
   progress, the partition read, and the key — it reports the `ESP` and
   `nixos` partitions it found and the fingerprint of the key it placed,
   which is the sops file's. The password is asked once.
4. **Reboot** into the disk (pull the stick). The firmware finds
   `\EFI\BOOT\BOOTX64.EFI` on the ESP without an entry. The first boot
   is the ordinary fort first boot with the key already in place: the
   seed unit is skipped, sops decrypts, wg0 comes up, k3s and flux
   bootstrap. The root partition is sized to the image and grows to the
   disk on this boot (`boot.growPartition` + `autoResize`).
5. **Delete the artifact** on your machine when you like: it holds no
   secret, and the host does not need it again. With a provider this is
   `fort provision`'s release step.
6. **Verify** from a mesh member: `ssh ops@<mesh_ip>`, then
   `kubectl get gitrepository -n flux-system` through the ops-ro
   kubeconfig — or `kubectl get nodes` behind the admin-key challenge if
   the host sets sfi.ops.admin.enable, where the operator's kubectl is
   cluster-admin after one unlock.

Nothing is registered anywhere: no stack, no `Pulumi.<host>.yaml`, no
state PR. `git log` on the manifest is the provenance of the provision.

## What is proven, and where

The runtime module and the variant were proven without hardware
(#287's sequencing step 1, 2026-09-18), on devbox under OVMF with a
throwaway `[baremetal]` host scaffolded and imaged by the real verbs:

- EDK II found the disk and started systemd-boot from the ESP's fallback
  path — no boot entry, no EFI variables touched.
- `ESP` and `nixos` mounted by label; on a disk grown from 6 G to 20 G
  the root partition and filesystem grew on the next boot (19.7 G).
- The host key decrypted the sops file (grafted into the image at the
  time; the channel is the writer's since forts#125): wg0 came up with
  the mesh address, k3s and flux-bootstrap started, 4 pods running.
- A virtio NIC carrying the manifest's `mac` got `[baremetal] ip`. Then
  the dock case: booted with **no** matching NIC, one hot-plugged 30 s
  later under a *different name* (`ens5`, not `ens3`) still got the
  address by MAC; wg0 and k3s had waited for it (`network-online` at
  37 s, k3s at 47 s) rather than starting without a route. A second NIC
  with another MAC stayed `unmanaged`.
- The weight of not knowing the box: closure 2.68 GiB vs 2.08 GiB for
  the qcow fort (the firmware bundle is 0.73 GiB of it), initrd 43 MiB
  vs 27 MiB, the raw image 6.5 GB. `enableAllHardware` is acceptable.

The writer and its channel are proven as far as a fake can take them
([baremetal-write.md](baremetal-write.md#what-is-proven-and-where)): the verb's four steps
over a fake `ssh`, the key archive against the reader's contract, and
the runtime with the reader enabled evaluated in CI as `plain-metal-fort`.

What only the first machine can prove: this firmware's fallback-path
behavior, this dock's NIC under this kernel and under the installer's,
the write itself, and that the installer shows the `nixos` label after
the write without a reboot. sfi/estate-hub#100 (zenbook) is that run.

## Later: the writer without a human (#7)

The `[baremetal]` table is the manifest half; the image half is done;
`fort baremetal write` is the writer for a machine someone can put a stick in. What
is not built: a netboot ramdisk that fetches and writes the image (PXE
from the lab's dnsmasq, or Redfish virtual media on a box with a BMC) and
a backend that owns power and boot order — the same three steps with
nobody at the keyboard. Until a headless box with a BMC exists, a human
at the power button is the honest delivery — and `bmc`, `boot_mac`,
`firmware` stay out of the table until something reads them. A consumer
laptop whose NIC sits in a Thunderbolt dock is not a PXE candidate.
