# The physical-host runtime contract (#287): an image that boots the
# machine rather than a description of it. The same two consumers as
# runtime/qemu.nix share it:
#
#   1. The bare `nixosConfigurations.<host>` — what `nixos-rebuild switch`
#      and the auto-rebuild loop (#93) evaluate on the host.
#   2. The `<host>-baremetal` image: the upstream `images.raw-efi` variant
#      layers virtualisation/disk-image.nix onto this config via
#      extendModules. The variant owns the disk layout — GPT, an ESP as
#      partition 1 (label `ESP`) and the root as partition 2 (ext4, label
#      `nixos`) — and systemd-boot on the ESP. This module supplies what
#      a machine needs that a VM does not. The image carries no host key
#      (#659): `fort baremetal write` places it on the written root over its ssh
#      session to the installer, before the first boot — the writer
#      channel of runtime/seed.nix (forts#125), enabled below so a root
#      without the key stops in the initrd rather than activating with
#      no secret.
#
# What makes the image hardware-neutral, so scaffold and mint need to
# know nothing about the box (the four facts a hand-generated
# hardware.nix carries, each answered without the machine):
#
#   - the disk: mounted by LABEL, never UUID — the labels are written by
#     the image build, so they are the same on every disk it is written to
#   - reaching the disk from the initrd: hardware.enableAllHardware, the
#     installer ISO's own profile — every storage controller module in the
#     initrd, plus the redistributable firmware (the installer boots
#     everything for the same reason). Fatter than a VM's initrd; the
#     price of not knowing the box
#   - the CPU: both vendors' microcode packages; the kernel applies the
#     one that matches, the other is a harmless miss
#   - the firmware: UEFI. systemd-boot is installed to the ESP's fallback
#     path (\EFI\BOOT\BOOTX64.EFI) at image-build time, where no EFI
#     variables exist to touch — so the image boots on any UEFI firmware
#     with no boot entry registered, and canTouchEfiVariables stays off on
#     the host too (a rebuild must not depend on efivars being writable).
#     A BIOS-only box is #287's hybrid image, not built until one exists.
#
# No bridge, no NetworkManager, no console=ttyS0: the LAN block is the
# host's own (scaffold renders it from [baremetal], matched by MAC where
# the manifest names one), and a physical box has a screen.
#
# A fort on hardware never sleeps (sfi/estate-hub#131). A VM has no lid
# and no suspend button; a machine has both, and a laptop with a closed
# lid is the most common first fort on hardware. logind's default on a
# lid close is suspend, which takes k3s, the mesh and the runners down
# with it — so the lid is ignored in all three of logind's states, and
# every sleep verb is refused at the source (sleep.conf), which also
# covers `systemctl suspend`, the suspend key and anything else that
# asks logind to sleep. On a box with no lid every line is a harmless
# no-op, which is the test that put it here.
#
# The test for what belongs in this module, as against the manifest's
# [baremetal] table or the host's own file: a line goes here when it is
# what every fort on hardware needs AND it is correct, or a harmless
# miss, on every machine the image might be written to (both vendors'
# microcode, the lid, the all-hardware initrd). A fact that needs a
# per-box value goes in the [baremetal] table once a verb reads it (mac,
# disk); a quirk nothing reads stays in the host file, which scaffold
# never overwrites. A machine class (laptop, workstation) gets no module
# of its own until two such facts share it.
#
# Priorities: mkDefault wherever the image variant defines the same
# value, so the extended config merges cleanly (as runtime/qemu.nix).
{ lib, ... }:

{
  imports = [ ./platform.nix ./seed.nix ];
  sfi.platform = "baremetal";
  sfi.seed.enable = lib.mkDefault true;

  hardware.enableAllHardware = true;
  hardware.cpu.amd.updateMicrocode = lib.mkDefault true;
  hardware.cpu.intel.updateMicrocode = lib.mkDefault true;

  fileSystems."/" = {
    device = lib.mkDefault "/dev/disk/by-label/nixos";
    autoResize = lib.mkDefault true;
    fsType = lib.mkDefault "ext4";
  };
  fileSystems."/boot" = {
    device = lib.mkDefault "/dev/disk/by-label/ESP";
    fsType = lib.mkDefault "vfat";
    options = [ "fmask=0077" "dmask=0077" ];
  };
  boot.growPartition = lib.mkDefault true;

  boot.loader.systemd-boot.enable = lib.mkDefault true;
  boot.loader.efi.canTouchEfiVariables = lib.mkDefault false;
  boot.loader.timeout = lib.mkDefault 1;

  # Never sleep — see the header. mkDefault on every key: a host that is
  # not a fort around the clock sets its own policy in its host file.
  services.logind.settings.Login = {
    HandleLidSwitch = lib.mkDefault "ignore";
    HandleLidSwitchExternalPower = lib.mkDefault "ignore";
    HandleLidSwitchDocked = lib.mkDefault "ignore";
  };
  systemd.sleep.settings.Sleep = {
    AllowSuspend = lib.mkDefault "no";
    AllowHibernation = lib.mkDefault "no";
    AllowHybridSleep = lib.mkDefault "no";
    AllowSuspendThenHibernate = lib.mkDefault "no";
  };

  # Pin the image file name to what the image flow expects
  # (result/nixos.img); the upstream default embeds the NixOS label.
  image.modules.raw-efi = {
    image.baseName = "nixos";
  };
}
