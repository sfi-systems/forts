package main

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The key archive is what the seed reader would have written (reader.sh,
// internal/seed's contract test): the two files at the paths sops-nix
// reads, 0600 and 0644, root's, with the trailing newline sshd wants.
func TestHostKeyTar(t *testing.T) {
	key, _ := newSSHKey("metal-fort")
	archive, err := hostKeyTar(key.private, key.public)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(bytes.NewReader(archive))
	got := map[string]*tar.Header{}
	body := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		got[h.Name] = h
		b, _ := io.ReadAll(tr)
		body[h.Name] = string(b)
	}
	for name, want := range map[string]struct {
		mode int64
		dir  bool
	}{
		"etc/":                             {0o755, true},
		"etc/ssh/":                         {0o755, true},
		"etc/ssh/ssh_host_ed25519_key":     {0o600, false},
		"etc/ssh/ssh_host_ed25519_key.pub": {0o644, false},
	} {
		h, ok := got[name]
		if !ok {
			t.Fatalf("archive lacks %s", name)
		}
		if h.Mode != want.mode || (h.Typeflag == tar.TypeDir) != want.dir || h.Uid != 0 || h.Gid != 0 || h.Uname != "root" {
			t.Errorf("%s: mode %o dir %v uid %d uname %q", name, h.Mode, h.Typeflag == tar.TypeDir, h.Uid, h.Uname)
		}
	}
	if len(got) != 4 {
		t.Errorf("archive has %d entries, want 4", len(got))
	}
	if body["etc/ssh/ssh_host_ed25519_key"] != strings.TrimRight(key.private, "\n")+"\n" {
		t.Errorf("private key body differs:\n%q", body["etc/ssh/ssh_host_ed25519_key"])
	}
	if body["etc/ssh/ssh_host_ed25519_key.pub"] != strings.TrimSpace(key.public)+"\n" {
		t.Errorf("public line differs: %q", body["etc/ssh/ssh_host_ed25519_key.pub"])
	}
}

func TestPartitionsByLabel(t *testing.T) {
	parts := partitionsByLabel("/dev/nvme0n1\n/dev/nvme0n1p1 ESP\n/dev/nvme0n1p2 nixos\n\n")
	if parts["ESP"] != "/dev/nvme0n1p1" || parts["nixos"] != "/dev/nvme0n1p2" || len(parts) != 2 {
		t.Errorf("got %v", parts)
	}
}

func TestCheckPlaced(t *testing.T) {
	key, _ := newSSHKey("metal-fort")
	fp, err := sshFingerprint(key.public)
	if err != nil {
		t.Fatal(err)
	}
	good := "600 root /tmp/tmp.x/etc/ssh/ssh_host_ed25519_key\n644 root /tmp/tmp.x/etc/ssh/ssh_host_ed25519_key.pub\n256 " + fp + " metal-fort (ED25519)\n"
	if err := checkPlaced(good, fp); err != nil {
		t.Errorf("good report refused: %v", err)
	}
	for name, bad := range map[string]string{
		"key mode":    strings.Replace(good, "600 root", "644 root", 1),
		"pub owner":   strings.Replace(good, "644 root", "644 nixos", 1),
		"fingerprint": strings.Replace(good, fp, "SHA256:AAAA", 1),
		"empty":       "",
	} {
		if err := checkPlaced(bad, fp); err == nil {
			t.Errorf("%s: a bad report passed", name)
		}
	}
}

func TestShellQuote(t *testing.T) {
	if q := shellQuote(`it's "x" $m`); q != `'it'\''s "x" $m'` {
		t.Errorf("got %s", q)
	}
}

// The verb end to end against a fake ssh on PATH: the script is the
// remote command, the data (the image, the key archive) is stdin, and the
// steps run in order — preflight, dd, the partition read, the key. The
// fake answers each step by the script it was handed and records what
// arrived on stdin.
func TestWriteDrivesTheInstaller(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "forts/metal-fort.toml", readFile(t, "testdata/forts/metal-fort.toml"))
	key, _ := newSSHKey("metal-fort")
	secrets := filepath.Join(root, "nixos/secrets/metal-fort.yaml")
	writeFile(t, root, "nixos/secrets/metal-fort.yaml", "ciphertext")
	tool := &fakeTool{plain: map[string]string{
		secrets: "ssh-host-key: |\n" + yamlIndent(key.private) + "ssh-host-key.pub: " + strings.TrimSpace(key.public) + "\n",
	}}
	fp, _ := sshFingerprint(key.public)

	image := filepath.Join(root, "metal-fort-nixos.img")
	os.WriteFile(image, bytes.Repeat([]byte("IMG"), 4096), 0o600)

	bin := t.TempDir()
	rec := filepath.Join(bin, "rec")
	os.MkdirAll(rec, 0o755)
	// The test narrows PATH to the fake's directory (below), so the fake
	// restores the PATH the test started with for its own tr and cat.
	// Not /usr/bin:/bin: on NixOS those hold env and sh and nothing else
	// (forts#341).
	fake := `#!/bin/sh
PATH=` + shellQuote(os.Getenv("PATH")) + `   # the test's PATH holds only this fake
# the remote command is the last argument; -O exit has none
for a in "$@"; do last=$a; done
# one line per call: the script argument spans lines
printf '%s' "$*" | tr '\n' ' ' >> ` + rec + `/argv; echo >> ` + rec + `/argv
case "$last" in
  *"dd of="*) cat > ` + rec + `/image ;;
  *"tar -x"*) cat > ` + rec + `/key.tar
     printf '600 root /tmp/m/etc/ssh/ssh_host_ed25519_key\n644 root /tmp/m/etc/ssh/ssh_host_ed25519_key.pub\n256 ` + fp + ` metal-fort (ED25519)\n' ;;
  *"PATH,LABEL"*) printf '/dev/nvme0n1\n/dev/nvme0n1p1 ESP\n/dev/nvme0n1p2 nixos\n' ;;
  *"lsblk -o"*) printf 'NAME SIZE TYPE RM FSTYPE LABEL MODEL\nnvme0n1 476.9G disk 0 Samsung\n' ;;
  *) ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)

	if err := baremetalWriteIn(root, []string{"metal-fort", "root@10.0.0.50", "--image", image, "--yes"}, tool); err != nil {
		t.Fatal(err)
	}
	// the image went through dd, byte for byte
	if got, _ := os.ReadFile(filepath.Join(rec, "image")); !bytes.Equal(got, bytes.Repeat([]byte("IMG"), 4096)) {
		t.Errorf("dd received %d bytes", len(got))
	}
	// the key archive went through tar
	archive, _ := os.ReadFile(filepath.Join(rec, "key.tar"))
	want, _ := hostKeyTar(key.private, key.public)
	if !tarEqual(t, archive, want) {
		t.Error("the key archive on the installer's stdin is not hostKeyTar's")
	}
	// the steps, in order, each over the pinned session to the target
	argv := strings.Split(strings.TrimSpace(readFile(t, filepath.Join(rec, "argv"))), "\n")
	if len(argv) != 5 {
		t.Fatalf("want 4 steps + the control exit, got %d:\n%s", len(argv), strings.Join(argv, "\n"))
	}
	// the scripts travel single-quoted inside `sh -c '…'`, so a quoted
	// path in them reads '\''/dev/…'\'' here: match the verb and the
	// device apart
	for i, step := range [][2]string{{"lsblk -o", "/dev/nvme0n1"}, {"dd of=", "/dev/nvme0n1"}, {"PATH,LABEL", "/dev/nvme0n1"}, {"mount ", "/dev/nvme0n1p2"}} {
		if !strings.Contains(argv[i], step[0]) || !strings.Contains(argv[i], step[1]) || !strings.Contains(argv[i], "root@10.0.0.50") {
			t.Errorf("step %d: want %q on %s to root@10.0.0.50, got %s", i+1, step[0], step[1], argv[i])
		}
		if !strings.Contains(argv[i], "StrictHostKeyChecking=accept-new") || !strings.Contains(argv[i], "ControlMaster=auto") {
			t.Errorf("step %d: not over the pinned control session: %s", i+1, argv[i])
		}
	}
	if !strings.Contains(argv[4], "-O exit") {
		t.Errorf("the session is not closed: %s", argv[4])
	}

	// --disk overrides the manifest's
	os.Remove(filepath.Join(rec, "argv"))
	if err := baremetalWriteIn(root, []string{"metal-fort", "root@10.0.0.50", "--image", image, "--disk", "/dev/sda", "--yes"}, tool); err != nil {
		t.Fatal(err)
	}
	// (the fake still answers the partition read with nvme paths; the
	// preflight and the dd are what --disk steers)
	if argv := strings.Split(readFile(t, filepath.Join(rec, "argv")), "\n"); !strings.Contains(argv[0], "/dev/sda") || !strings.Contains(argv[1], "dd of=") || !strings.Contains(argv[1], "/dev/sda") {
		t.Errorf("--disk ignored:\n%s", argv)
	}
}

// What the verb refuses before it touches the machine: a host a provider
// raises, a missing image, the wrong artifact kind, no disk, no key.
func TestBaremetalCmdDispatches(t *testing.T) {
	for _, args := range [][]string{nil, {"erase"}, {"write"}} {
		if err := baremetalCmd(args); err == nil || !strings.Contains(err.Error(), "usage: fort baremetal write") {
			t.Errorf("%v: want the family's usage, got %v", args, err)
		}
	}
}

func TestWriteRefuses(t *testing.T) {
	root := t.TempDir()
	for _, m := range []string{"metal-fort", "lab-fort"} {
		writeFile(t, root, "forts/"+m+".toml", readFile(t, "testdata/forts/"+m+".toml"))
	}
	image := filepath.Join(root, "x.img")
	os.WriteFile(image, []byte("IMG"), 0o600)
	t.Setenv("PATH", t.TempDir()) // no ssh: a run that reaches it fails by name

	tool := &fakeTool{plain: map[string]string{}}
	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"usage":    {[]string{"metal-fort"}, "usage: fort baremetal write"},
		"provider": {[]string{"lab-fort", "root@x", "--yes"}, "fort provision lab-fort"},
		"no image": {[]string{"metal-fort", "root@x", "--image", filepath.Join(root, "none.img"), "--yes"}, "fort image metal-fort"},
		"not raw":  {[]string{"metal-fort", "root@x", "--image", filepath.Join(root, "forts/metal-fort.toml"), "--yes"}, "*.img"},
		"no key":   {[]string{"metal-fort", "root@x", "--image", image, "--yes"}, "fort mint metal-fort"},
	} {
		err := baremetalWriteIn(root, tc.args, tool)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: want %q, got %v", name, tc.want, err)
		}
	}
	// no disk anywhere
	writeFile(t, root, "forts/bare.toml", "mesh_ip = \"10.1.0.93\"\n[baremetal]\nip = \"10.0.0.93\"\n")
	err := baremetalWriteIn(root, []string{"bare", "root@x", "--image", image, "--yes"}, tool)
	if err == nil || !strings.Contains(err.Error(), "--disk") {
		t.Errorf("no disk: got %v", err)
	}
	// the key is read before ssh is: a readable key and no ssh names ssh
	key, _ := newSSHKey("metal-fort")
	writeFile(t, root, "nixos/secrets/metal-fort.yaml", "ciphertext")
	tool.plain[filepath.Join(root, "nixos/secrets/metal-fort.yaml")] = "ssh-host-key: |\n" + yamlIndent(key.private) + "ssh-host-key.pub: " + strings.TrimSpace(key.public) + "\n"
	err = baremetalWriteIn(root, []string{"metal-fort", "root@x", "--image", image, "--yes"}, tool)
	if err == nil || !strings.Contains(err.Error(), "ssh is not on PATH") {
		t.Errorf("no ssh: got %v", err)
	}
}

func tarEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	read := func(raw []byte) map[string]string {
		out := map[string]string{}
		tr := tar.NewReader(bytes.NewReader(raw))
		for {
			h, err := tr.Next()
			if err != nil {
				return out
			}
			body, _ := io.ReadAll(tr)
			out[h.Name] = fmt.Sprintf("%o %s", h.Mode, body)
		}
	}
	x, y := read(a), read(b)
	if len(x) != len(y) || len(x) == 0 {
		return false
	}
	for k, v := range x {
		if y[k] != v {
			return false
		}
	}
	return true
}
