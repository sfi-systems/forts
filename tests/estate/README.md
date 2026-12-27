# tests/estate — a three-fort fixture estate

The smallest estate the framework's modules can evaluate against: three
plain forts, their manifests, the mesh peers file, the per-host sops
rules, the lab CA and a secrets file per host with the key names and no
values. Nothing here decrypts and nothing here is real.

The forts are the plain shape on each platform (forts#142). `plain-fort`
is a lab VM: `[libvirt]`, the qcow runtime, a static LAN block.
`plain-cloud-fort` is a linode: `[linode]`, the linode runtime, no LAN
block. `plain-metal-fort` is a machine: `[baremetal]`, the baremetal
runtime, the LAN block matched by MAC, and the seed reader on the writer
channel (forts#125). None has a `[cluster]` table, so none runs k3s or
flux. The set is what proves the two tables of a manifest decide two
things — the provider table picks the runtime module, the `[cluster]`
table picks the cluster — and that the seed reader composes on every
platform the runtime modules name.

`estate.toml` names a forge hub (`[hubs.forge]`) in another estate, and
`mesh/peers.json` carries that host as `remotes.forge`. The pair is what
`modules/lab-dns.nix` derives the forge pin from (forts#26), so the eval
below proves the derivation. `tests/init-estate.sh` is the other half:
the estate `fort estate init` renders names no forge host, and that fort gets
no pin.

`estate.toml` also names one operator device (`operator_keys`, a
throwaway key): the framework ships no operator key, so a fort of an
estate that names none does not evaluate (forts#81,
`modules/ops/account.nix`).

`nixos/hosts/<host>/` is what `fort scaffold <host>` renders into
this tree; `TestFixtureEstateIsScaffoldOutput` keeps it so, and that test
also names the hosts this file lists — a fort added here must gain a
`nixosConfigurations` entry in `flake.nix` and an eval line in the nix
job of `.gitea/workflows/checks.yaml`. CI evaluates each host, which is
how it proves the module outputs compose into a host — the eval, not a
build.
