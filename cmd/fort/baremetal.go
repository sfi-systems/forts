package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"gitea.zen.lofi/sfi/forts/internal/manifest"
	"gitea.zen.lofi/sfi/forts/internal/tools"
	"golang.org/x/crypto/ssh"
)

// baremetal write is the baremetal writer (forts#125; the design is #7): the
// one verb a [baremetal] host has where a provider host has `fort provision`.
// A hypervisor or a cloud takes a disk image directly; hardware needs
// something running on the machine to put the image on its disk. That
// something is the stock NixOS minimal ISO on a USB stick, booted by a
// human, with a throwaway root password — and this verb, which drives
// it over ssh from the author's machine:
//
//  1. preflight — the target disk exists, is a whole disk, and nothing on
//     it is mounted (the stick, or a running system, would be);
//  2. the write — the artifact `fort image` built streams through the
//     session into `dd` on the disk, as the runbook did by hand;
//  3. the key — the written root is mounted and the host's ssh host key
//     (the pair `fort mint` wrote into the sops file) lands on it as
//     /etc/ssh/ssh_host_ed25519_key (0600) and .pub (0644), through the
//     same session, before the machine ever boots the image.
//
// Step 3 is the baremetal platform's seed channel — the "writer" channel
// of modules/runtime/seed.nix. The other platforms hand the key to the
// host at boot (the Metadata service, a NoCloud volume) and the initrd
// reader places it; here the key is on the root already, and the reader's
// ConditionPathExists is the whole read. The decision of 2026-12-27 on
// #125 chose this over a second USB stick carrying the key: the key
// travels once, over ssh, from a sops read in memory to the target's
// filesystem, and nothing holds it in plain text waiting for a wipe. It
// is what nixos-anywhere does with --extra-files.
//
// Trust in the session: the installer's host key is new on every boot of
// the stick, so there is nothing to verify it against. The verb pins it
// for the run — a fresh known_hosts file, accept-new, and one ssh control
// connection every step reuses — and prints its fingerprint, which the
// operator can read off the installer's console (`ssh-keygen -lf
// /etc/ssh/ssh_host_ed25519_key.pub` there). The control connection also
// means the throwaway password is typed once.
//
// Nothing is registered anywhere: no stack, no state PR. `git log` on
// the manifest is the provenance, as docs/reference/baremetal.md says.
//
// `baremetal` is a verb family (as `link` and `layer` are): the verbs a
// machine needs that a provider host does not. `write` is the first; the
// netboot and BMC deliveries of #7 would be its siblings.
func baremetalCmd(args []string) error {
	if len(args) < 1 {
		return errors.New(baremetalUsage)
	}
	switch args[0] {
	case "write":
		return baremetalWrite(args[1:])
	}
	return errors.New(baremetalUsage)
}

const baremetalUsage = "usage: fort baremetal write <host> <user@installer> [--image <path>] [--disk <dev>] [--yes]"

func baremetalWrite(args []string) error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	return baremetalWriteIn(root, args, sopsCLI{root: root})
}

func baremetalWriteIn(root string, args []string, tool secretsTool) error {
	if len(args) < 2 || strings.HasPrefix(args[0], "-") || strings.HasPrefix(args[1], "-") {
		return errors.New(baremetalUsage)
	}
	host, target := args[0], args[1]
	fs := flag.NewFlagSet("baremetal", flag.ContinueOnError)
	imagePath := fs.String("image", "", "the raw image fort image built (default ~/.cache/forts/<host>-nixos.img)")
	disk := fs.String("disk", "", "the disk to write, as the installer names it (default: the manifest's [baremetal] disk)")
	yes := fs.Bool("yes", false, "write without the prompt (an agent, a script)")
	if err := fs.Parse(args[2:]); err != nil {
		return err
	}
	if err := needsTTYOrYes("baremetal write", *yes); err != nil {
		return err
	}

	entry, err := manifest.Load(root, host)
	if err != nil {
		return err
	}
	b := entry.Baremetal()
	if b == nil {
		return fmt.Errorf("host %q is [%s]: a provider raises it — fort provision %s; fort baremetal write is the writer for a [baremetal] host", host, entry.Provider, host)
	}
	if *disk == "" {
		*disk = b.Disk
	}
	if *disk == "" {
		return fmt.Errorf("no disk to write: set disk in [baremetal] of %s, or pass --disk /dev/…", manifest.Path(host))
	}
	if *imagePath == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		*imagePath = filepath.Join(home, ".cache", "forts", host+"-nixos.img")
	}
	st, err := os.Stat(*imagePath)
	if err != nil {
		return fmt.Errorf("the image: %w — fort image %s builds it", err, host)
	}
	if filepath.Ext(*imagePath) != ".img" {
		return fmt.Errorf("%s: a [baremetal] host boots the raw image fort image %s built (*.img)", *imagePath, host)
	}

	// The key first: a sops file that cannot be read stops the verb before
	// the disk is touched, as provision reads the seed before the apply.
	private, public, err := hostKeyPair(tool, root, host)
	if err != nil {
		return fmt.Errorf("the host key for the writer channel: %w", err)
	}
	fingerprint, err := sshFingerprint(public)
	if err != nil {
		return fmt.Errorf("%s: ssh-host-key.pub: %w", filepath.Join("nixos/secrets", host+".yaml"), err)
	}
	archive, err := hostKeyTar(private, public)
	if err != nil {
		return err
	}

	sess, err := openWriterSession(target)
	if err != nil {
		return err
	}
	defer sess.close()

	// 1. preflight
	fmt.Printf("== %s: the disk %s\n", target, *disk)
	out, err := sess.output(preflightScript(*disk), nil)
	if err != nil {
		return fmt.Errorf("preflight on %s: %w", target, err)
	}
	fmt.Print(indent(out, "   "))
	if fp := sess.installerFingerprint(); fp != "" {
		fmt.Printf("   installer host key %s (new on every boot of the stick; compare on its console)\n", fp)
	}
	if !*yes {
		fmt.Printf("write %s (%d MiB) to %s on %s? Everything on the disk is destroyed. [y/N] ", filepath.Base(*imagePath), st.Size()>>20, *disk, target)
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
		default:
			return fmt.Errorf("not confirmed; nothing written")
		}
	}

	// 2. the write
	img, err := os.Open(*imagePath)
	if err != nil {
		return err
	}
	defer img.Close()
	fmt.Printf("== writing %s → %s:%s\n", *imagePath, target, *disk)
	if err := sess.run(writeScript(*disk), img, os.Stdout); err != nil {
		return fmt.Errorf("the write to %s: %w", *disk, err)
	}
	out, err = sess.output(partitionsScript(*disk), nil)
	if err != nil {
		return fmt.Errorf("re-reading %s after the write: %w", *disk, err)
	}
	parts := partitionsByLabel(out)
	rootPart, espPart := parts["nixos"], parts["ESP"]
	if rootPart == "" || espPart == "" {
		return fmt.Errorf("after the write %s shows no ESP + nixos pair — is it the raw-efi image?\n%s", *disk, indent(out, "   "))
	}
	fmt.Printf("   ESP %s, root %s\n", espPart, rootPart)

	// 3. the key
	fmt.Printf("== placing the host key on %s\n", rootPart)
	out, err = sess.output(placeKeyScript(rootPart), bytes.NewReader(archive))
	if err != nil {
		return fmt.Errorf("placing the key on %s: %w", rootPart, err)
	}
	if err := checkPlaced(out, fingerprint); err != nil {
		return fmt.Errorf("the key on %s: %w\n%s", rootPart, err, indent(out, "   "))
	}
	fmt.Printf("   /etc/ssh/ssh_host_ed25519_key (0600) and .pub (0644), %s — the pair fort mint wrote\n", fingerprint)

	fmt.Printf("== done. Pull the stick and reboot %s.\n", host)
	fmt.Println("   The firmware boots systemd-boot from the ESP's fallback path; the initrd finds the key")
	fmt.Println("   (\"sfi-seed: host key present on the root, nothing to do\"), sops decrypts, wg0 comes up.")
	if entry.MeshIP != "" {
		fmt.Printf("   Then, from a mesh member: ssh ops@%s\n", entry.MeshIP)
	}
	return nil
}

// writerSession is the one ssh connection of a run: a control master
// every step reuses (the throwaway password once), a known_hosts file of
// its own with accept-new (the installer's key is new on every boot, so
// the operator's file must not learn it, and a stale entry there must not
// refuse the run), and a scratch dir that goes away with the session.
type writerSession struct {
	target string
	dir    string
	ssh    func(args ...string) *exec.Cmd
}

func openWriterSession(target string) (*writerSession, error) {
	run, err := tools.Runner("ssh")
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "fort-write-")
	if err != nil {
		return nil, err
	}
	return &writerSession{target: target, dir: dir, ssh: run}, nil
}

// run executes a script on the installer with the given stdin; the
// script arrives as its own argument, so the data on stdin is the
// script's (the image, the key archive), never mixed with it.
func (s *writerSession) run(script string, stdin io.Reader, stdout io.Writer) error {
	cmd := s.ssh(s.remoteArgs(script)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, os.Stderr
	return cmd.Run()
}

func (s *writerSession) output(script string, stdin io.Reader) (string, error) {
	var out bytes.Buffer
	err := s.run(script, stdin, &out)
	return out.String(), err
}

// remoteArgs: the ssh options, the target, and the script as the remote
// command — `sh -c '<script>'`, single-quoted for the remote shell, so a
// `$m` or a `"` in the script is the script's own.
func (s *writerSession) remoteArgs(script string) []string {
	return []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + filepath.Join(s.dir, "cm"),
		"-o", "ControlPersist=120",
		"-o", "UserKnownHostsFile=" + filepath.Join(s.dir, "known_hosts"),
		"-o", "StrictHostKeyChecking=accept-new",
		s.target,
		"sh -c " + shellQuote(script),
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// installerFingerprint reads the key accept-new pinned on the first
// connection, for the operator to compare with the installer's console.
// Empty when nothing was recorded (a fake in a test).
func (s *writerSession) installerFingerprint() string {
	raw, err := os.ReadFile(filepath.Join(s.dir, "known_hosts"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if _, _, key, _, _, err := ssh.ParseKnownHosts([]byte(line)); err == nil {
			return ssh.FingerprintSHA256(key)
		}
	}
	return ""
}

func (s *writerSession) close() {
	cmd := s.ssh("-o", "ControlPath="+filepath.Join(s.dir, "cm"), "-O", "exit", s.target)
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	cmd.Run()
	os.RemoveAll(s.dir)
}

// The scripts the installer runs. POSIX sh, `set -e`; the installer is
// the NixOS minimal ISO, which carries util-linux (lsblk, blockdev),
// coreutils, GNU tar, udevadm and openssh.

// preflightScript refuses a disk that is not a whole block device or that
// has a mounted filesystem — the stick the installer booted from, or a
// system that is running — and otherwise prints what is about to be
// overwritten.
func preflightScript(disk string) string {
	return `set -e
disk=` + shellQuote(disk) + `
if [ ! -b "$disk" ]; then echo "fort baremetal write: $disk is not a block device on the installer (lsblk to list them)" >&2; exit 3; fi
if [ "$(lsblk -dnro TYPE "$disk")" != disk ]; then echo "fort baremetal write: $disk is not a whole disk (lsblk TYPE $(lsblk -dnro TYPE "$disk"))" >&2; exit 3; fi
if [ -n "$(lsblk -nro MOUNTPOINTS "$disk" | tr -d '[:space:]')" ]; then
  echo "fort baremetal write: a filesystem on $disk is mounted — the stick, or a running system?" >&2
  lsblk -o NAME,SIZE,TYPE,FSTYPE,LABEL,MOUNTPOINTS "$disk" >&2
  exit 4
fi
lsblk -o NAME,SIZE,TYPE,RM,FSTYPE,LABEL,MODEL "$disk"`
}

// writeScript is the runbook's dd: the image on stdin, fsync at the end,
// progress on stderr (inherited, so the operator watches it).
func writeScript(disk string) string {
	return `set -e
dd of=` + shellQuote(disk) + ` bs=4M conv=fsync status=progress
sync`
}

// partitionsScript makes the kernel re-read the table the image carries
// and waits (bounded) for udev to label the two partitions, then lists
// them as `PATH LABEL` lines for partitionsByLabel.
func partitionsScript(disk string) string {
	return `set -e
disk=` + shellQuote(disk) + `
blockdev --rereadpt "$disk" 2>/dev/null || true
udevadm settle 2>/dev/null || true
i=0
while [ "$i" -lt 30 ]; do
  if lsblk -nro PATH,LABEL "$disk" | grep -q ' nixos$'; then break; fi
  sleep 1
  i=$((i + 1))
done
lsblk -nro PATH,LABEL "$disk"`
}

// partitionsByLabel reads `lsblk -nro PATH,LABEL` output: label → path,
// for the rows that carry a label.
func partitionsByLabel(out string) map[string]string {
	parts := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 {
			parts[f[1]] = f[0]
		}
	}
	return parts
}

// placeKeyScript mounts the written root, extracts the key archive from
// stdin onto it (GNU tar as root keeps the archive's modes and owner),
// and prints what landed — the modes and the fingerprint checkPlaced
// reads — before unmounting. The mount point is a fresh dir on the
// installer's tmpfs; nothing of the key stays there.
func placeKeyScript(part string) string {
	return `set -e
m=$(mktemp -d)
mount ` + shellQuote(part) + ` "$m"
trap 'umount "$m" 2>/dev/null || true' EXIT
tar -x -p -C "$m"
sync
stat -c '%a %U %n' "$m/etc/ssh/ssh_host_ed25519_key" "$m/etc/ssh/ssh_host_ed25519_key.pub"
ssh-keygen -lf "$m/etc/ssh/ssh_host_ed25519_key.pub"
umount "$m"
trap - EXIT`
}

// checkPlaced reads placeKeyScript's report: the key 0600 root, the .pub
// 0644 root, and the fingerprint of what landed equal to the sops file's.
func checkPlaced(out, fingerprint string) error {
	var key, pub, fp bool
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		switch {
		case len(f) == 3 && strings.HasSuffix(f[2], "/etc/ssh/ssh_host_ed25519_key"):
			key = f[0] == "600" && f[1] == "root"
		case len(f) == 3 && strings.HasSuffix(f[2], "/etc/ssh/ssh_host_ed25519_key.pub"):
			pub = f[0] == "644" && f[1] == "root"
		case len(f) >= 2 && strings.HasPrefix(f[1], "SHA256:"):
			fp = f[1] == fingerprint
		}
	}
	switch {
	case !key:
		return fmt.Errorf("ssh_host_ed25519_key is not 0600 root")
	case !pub:
		return fmt.Errorf("ssh_host_ed25519_key.pub is not 0644 root")
	case !fp:
		return fmt.Errorf("the fingerprint on the disk is not %s", fingerprint)
	}
	return nil
}

// hostKeyTar is the key as an archive: etc/ssh/ssh_host_ed25519_key
// (0600) and .pub (0644), root-owned, the two directories above them —
// what `tar -x -C <root>` turns into the files the seed reader would
// have written (reader.sh: the same paths, the same modes).
func hostKeyTar(private, public string) ([]byte, error) {
	private = strings.TrimRight(private, "\n") + "\n"
	public = strings.TrimSpace(public) + "\n"
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	now := time.Now()
	add := func(name string, mode int64, body string, dir bool) error {
		h := &tar.Header{Name: name, Mode: mode, Uid: 0, Gid: 0, Uname: "root", Gname: "root", ModTime: now}
		if dir {
			h.Typeflag = tar.TypeDir
		} else {
			h.Typeflag = tar.TypeReg
			h.Size = int64(len(body))
		}
		if err := tw.WriteHeader(h); err != nil {
			return err
		}
		if !dir {
			_, err := io.WriteString(tw, body)
			return err
		}
		return nil
	}
	for _, step := range []struct {
		name string
		mode int64
		body string
		dir  bool
	}{
		{"etc/", 0o755, "", true},
		{"etc/ssh/", 0o755, "", true},
		{"etc/ssh/ssh_host_ed25519_key", 0o600, private, false},
		{"etc/ssh/ssh_host_ed25519_key.pub", 0o644, public, false},
	} {
		if err := add(step.name, step.mode, step.body, step.dir); err != nil {
			return nil, err
		}
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// sshFingerprint is the SHA256 fingerprint of a public key line, as
// ssh-keygen -l prints it.
func sshFingerprint(publicLine string) (string, error) {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(publicLine))
	if err != nil {
		return "", err
	}
	return ssh.FingerprintSHA256(key), nil
}
