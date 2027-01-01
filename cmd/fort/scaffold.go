package main

import (
	"bytes"
	"embed"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"text/template"

	"gitea.zen.lofi/sfi/forts/internal/estate"
	"gitea.zen.lofi/sfi/forts/internal/manifest"
)

//go:embed templates/scaffold
var scaffoldTemplates embed.FS

// hostView is the template context for one host's generated files —
// manifest facts plus the lab defaults the create-nixos playbook used, so
// hosts scaffolded before and after it agree.
type hostView struct {
	Hostname     string
	IP           string
	MeshIP       string
	LanPrefix    int
	LanGateway   string
	LanDNS       []string
	StateVersion string
	// Datastore is [cluster] datastore (#426), resolved: the host sets
	// sfi.k3s.datastore, and modules/k3s-server.nix maps it to
	// services.k3s.clusterInit. Always rendered on a cluster host — the
	// datastore is a positive declaration, with no silent default in
	// the host file.
	Datastore string
	// AuditLogging is [cluster] audit_logging (#626): the host sets
	// sfi.k3s.auditLog.enable. False renders nothing — a fort that does
	// not audit carries no block, as with an empty pv list above.
	AuditLogging bool
	// Cloud hosts (a cloud provider table): the runtime-linode shape —
	// no LAN block, zram, Lish break-glass.
	Cloud        bool
	Provider     string
	Region       string
	InstanceType string
	// Baremetal hosts ([baremetal]): the lab shape on a physical machine
	// — runtime-baremetal instead of runtime-qemu, the LAN block matched
	// by MAC when the manifest names one (#287).
	Baremetal bool
	MAC       string
	// RepoURL: the estate's git URL (estate.toml), the FluxInstance's
	// source and auto-rebuild's pull.
	RepoURL string
	// Anonymous: the estate is on the anonymous route (estate.toml
	// [source], forts#167) — an https clone of a public repo with no
	// credential. The FluxInstance names no pullSecret, and the host
	// file's comments name no deploy key, because fort mint mints none.
	Anonymous bool
	// MeshInterface: the estate's mesh interface (estate.toml `interface`,
	// else wg0).
	MeshInterface string
	// Zone: the estate's mesh zone (estate.toml `zone`, else <name>.mesh;
	// forts#45): what every host on the mesh is named under.
	Zone string
	// Estate: the estate's name (estate.toml `name`): cluster-vars
	// ESTATE_NAME, the identity label beside cluster on every metric and
	// log line the fort emits (forts#50).
	Estate string
	// Plain: a fort with no [cluster] table — the baseline host shape
	// (hardened, the mesh, the ops account + the ops verbs, the shell; no
	// k3s/flux) and no fleet surface at all.
	Plain bool
	// Links is the manifest's [links.<name>] tables (forts#55): one
	// sfi.links.<name> block per estate this host is on the mesh of,
	// and the links module imported. Empty on a host that links
	// nowhere, which renders nothing — most forts.
	Links []linkView
}

// linkView is one [links.<name>] table as links.nix.gotpl renders it:
// the four facts the module needs at build time (repo, interface, zone,
// port, address) and the names a comment reads. roles and the secret's
// name default in modules/links.nix.
type linkView struct {
	Name, Ref, Repo, Interface, Zone, Address string
	Port                                      int
	// Prefix: the other mesh's prefix length when not the default 24
	// (manifest prefix, forts#161); 0 renders nothing.
	Prefix int
	// KnownHosts: the other estate's forge pin (manifest known_hosts),
	// rendered as sfi.links.<name>.knownHosts; "" renders nothing and
	// the module's default (this estate's own pin) stands.
	KnownHosts string
}

// linkViews is the manifest's links in name order, for the templates.
func linkViews(entry manifest.Host) []linkView {
	var out []linkView
	for _, name := range entry.LinkNames() {
		l := entry.Links[name]
		out = append(out, linkView{Name: name, Ref: l.Ref(), Repo: estate.WithGit(l.Estate), Interface: l.InterfaceName(), Zone: l.ZoneName(), Address: l.Address, Port: l.Port, Prefix: l.Prefix, KnownHosts: l.KnownHosts})
	}
	return out
}

// linksImport is the import line a host with links carries, as the
// host templates spell it (nixEnsureImport matches on the module alone).
const linksImport = "inputs.forts.nixosModules.links"

// renderLinksBlock is the sfi.links.<name> block(s) for the host's
// links, as the host templates render them — what `fort link add`
// appends to a host file that exists, and scaffold's re-run too
// (ensureLinks), so a fresh host and a hub that gained a link later
// carry the same text.
func renderLinksBlock(entry manifest.Host) (string, error) {
	tpl, err := template.ParseFS(scaffoldTemplates, "templates/scaffold/links.nix.gotpl")
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := tpl.ExecuteTemplate(&b, "links.nix.gotpl", hostView{Links: linkViews(entry)}); err != nil {
		return "", err
	}
	return strings.Trim(b.String(), "\n"), nil
}

// ensureLinks is the text edit that brings an existing host file up to
// its manifest's links: the module imported, and one block per link
// the file does not set yet. Each block is rendered alone, so a hub
// with one link in the file and a new one in the manifest gains only
// the new one, under the one marker the mirror test looks for
// (sfi.links.<name>).
func ensureLinks(text string, entry manifest.Host) (string, error) {
	if len(entry.Links) == 0 {
		return text, nil
	}
	out, err := nixEnsureImport(text, linksImport)
	if err != nil {
		return "", err
	}
	for _, name := range entry.LinkNames() {
		one := entry
		one.Links = map[string]manifest.Link{name: entry.Links[name]}
		block, err := renderLinksBlock(one)
		if err != nil {
			return "", err
		}
		if out, err = nixEnsureBlock(out, "sfi.links."+name, block); err != nil {
			return "", err
		}
	}
	return out, nil
}

// scaffoldFile is one rendered file: repo-relative path + content — or,
// when edit is set, an append to a file that already exists (the hub
// directory's kustomization gaining the fort's line). Appends are
// text-level so comments survive, and idempotent: a line already there
// is kept, never doubled. An edit whose file does not exist yet falls
// back to content, the whole file as the first fort renders it.
type scaffoldFile struct {
	path    string
	content []byte
	note    string
	edit    func(string) (string, error)
	// editNote, when set, is what the report says when edit changed an
	// existing file — what was added, not the fresh render's note.
	editNote string
	// class is who owns the file after the first commit (below).
	class renderClass
}

// renderClass is who owns a rendered file after the first commit
// (oss/forts#345). The marks every author verb prints are the classes,
// and each class is one rule:
//
//	◆ default  — the framework owns the content. The file equals the
//	             render, or `fort check` warns; `fort scaffold --refresh`
//	             rewrites it. An estate's change to one is a kustomize
//	             patch beside it, never an edit of it.
//	○ anchored — the framework owns some lines. The render's lines must
//	             be present; the estate appends freely; nothing rewrites
//	             it. The files the verbs append to.
//	● owned    — the estate's from the first commit. Seeded once, never
//	             compared, never rewritten. The host files.
//
// The zero value is owned: a file nobody classified is the estate's.
type renderClass int

const (
	classOwned renderClass = iota
	classAnchored
	classDefault
)

// freshMark is what a fresh write of the file prints: ◆ for a default,
// whose content the framework keeps owning, ● for the rest — new, and
// the estate's from here. An anchored file shows its class on the
// re-runs, as ○: kept, or appended to.
func (c renderClass) freshMark() rune {
	if c == classDefault {
		return '◆'
	}
	return '●'
}

// scaffoldOpts are the two flags of fort scaffold.
type scaffoldOpts struct {
	refresh bool // rewrite the ◆ defaults that differ from the render
	diff    bool // print the difference per ◆ default that differs; write nothing
}

// scaffold renders a host's generated surface from its manifest:
// the nix host dir (default.nix in the lab or cloud shape, secrets.nix)
// and, for a flux cluster, flux/clusters/<host>/ + the apps root
// kustomization and the gateway battery under it — the files the
// playbook-era cluster-init laid down for lab VMs, one generator for lab
// and cloud now. Pure generator; each file has a class (renderClass):
// the host files are the estate's and are seeded once, the files the
// verbs append to are anchored and gain their lines, and the flux
// cluster files are ◆ defaults that equal the render or say so. A re-run
// fills gaps and names the defaults that drifted; --refresh takes this
// release's defaults. The identity half (keys, sops rules, deploy key,
// canary) is `fort mint`, run after this.
//
// The gateway battery — the Gateway with its http listener, the
// catch-all redirect, their kustomization — is every cluster fort's,
// rendered here and not on the first `fort add` with an http need
// (oss/fort-layers#13): a hub whose first hostname is a layer's stack
// has no app to trigger it, and the two verbs that append to it (add,
// a layer's scaffold) then find one shape, whichever came first. The
// `gateway` entry of the apps root is the one list item scaffold appends
// to an existing file, beside cluster-vars' ESTATE_NAME: a fort
// scaffolded before the battery moved here gains it on a re-run.
func scaffold(args []string) error {
	fs := flag.NewFlagSet("scaffold", flag.ContinueOnError)
	var o scaffoldOpts
	fs.BoolVar(&o.refresh, "refresh", false, "rewrite the ◆ defaults that differ from this release's render (never a ● or ○ file)")
	fs.BoolVar(&o.diff, "diff", false, "print the difference per ◆ default that differs, and write nothing")
	var rest []string
	for len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		rest = append(rest, args[0])
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest = append(rest, fs.Args()...)
	if len(rest) != 1 {
		return fmt.Errorf("usage: fort scaffold <host> [--refresh | --diff]")
	}
	host := rest[0]
	if strings.HasSuffix(host, ".toml") {
		// A manifest path (forts/web3.toml, forts#197) names its fort.
		h, err := hostFromManifestPath(host)
		if err != nil {
			return err
		}
		host = h
	}
	root, err := repoRoot()
	if err != nil {
		return err
	}
	entry, err := manifest.Load(root, host)
	if err != nil {
		return err
	}
	est, err := estate.Load(root)
	if err != nil {
		return err
	}
	files, err := renderScaffold(host, entry, est)
	if err != nil {
		return err
	}

	fmt.Printf("⛫ %s   (%s)\n", host, scaffoldShape(entry))
	if ip, pf, gw, dns, ok := lanKeys(entry); ok {
		p, g, d := lanBlock(ip, pf, gw, dns)
		fmt.Printf("  lan: %s\n", lanSummary(ip, p, g, d, gw != "", len(dns) > 0))
	}
	written, err := applyScaffold(root, host, files, o, os.Stdout)
	if err != nil {
		return err
	}
	if o.diff {
		fmt.Printf("\nnothing written (--diff). fort scaffold %s --refresh takes this release's defaults\n", host)
		return nil
	}
	fmt.Printf("\n%d file(s) written. next: fort mint %s\n", written, host)
	return nil
}

// applyScaffold lays the render down under root and reports each file in
// the marked-tree shape. Force-no per file is the rule for ● and ○: an
// existing file is kept (○), an edit appends what is missing. A ◆ default
// that exists is compared with the render: equal prints ◆, different
// prints ○ and names the flag, and only --refresh rewrites it. --diff
// writes nothing and prints each difference.
func applyScaffold(root, host string, files []scaffoldFile, o scaffoldOpts, w io.Writer) (int, error) {
	written := 0
	write := func(path string, b []byte) error {
		if o.diff {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, path)), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(root, path), b, 0o644); err != nil {
			return err
		}
		written++
		return nil
	}
	for _, f := range files {
		mark, status := f.class.freshMark(), f.note
		switch {
		case f.edit != nil && (f.content == nil || exists(root, f.path)):
			mark = '○'
			raw, err := os.ReadFile(filepath.Join(root, f.path))
			if err != nil {
				return written, err
			}
			out, err := f.edit(string(raw))
			if err != nil {
				return written, fmt.Errorf("%s: %w", f.path, err)
			}
			if out == string(raw) {
				status = "exists — kept (already listed)"
			} else {
				if f.editNote != "" {
					status = f.editNote
				}
				if err := write(f.path, []byte(out)); err != nil {
					return written, err
				}
			}
		case exists(root, f.path) && f.class == classDefault:
			raw, err := os.ReadFile(filepath.Join(root, f.path))
			if err != nil {
				return written, err
			}
			switch {
			case bytes.Equal(raw, f.content):
				status = "matches the render"
			case o.refresh:
				status = "refreshed — this release's render (the previous content was a hand edit or an older render)"
				if err := write(f.path, f.content); err != nil {
					return written, err
				}
			default:
				mark = '○'
				status = fmt.Sprintf("exists — differs from the render (a ◆ default; fort scaffold %s --refresh takes this release's, or move the change into a patch beside it)", host)
				if o.diff {
					fmt.Fprintf(w, "%c %-44s %s\n", mark, f.path, status)
					fmt.Fprint(w, renderDiff(root, f))
					continue
				}
			}
		case exists(root, f.path) && f.class == classAnchored:
			mark, status = '○', "exists — kept (anchored: the estate appends to it; scaffolding never rewrites it)"
		case exists(root, f.path):
			mark, status = '○', "exists — kept (the estate's; scaffolding never overwrites it)"
		default:
			if o.diff {
				status = "would be written"
			}
			if err := write(f.path, f.content); err != nil {
				return written, err
			}
		}
		fmt.Fprintf(w, "%c %-44s %s\n", mark, f.path, status)
	}
	return written, nil
}

// scaffoldDrift is the ◆ defaults of a render that exist under root and
// differ from it: what `fort check` warns about and `--refresh` rewrites.
func scaffoldDrift(root string, files []scaffoldFile) []scaffoldFile {
	var out []scaffoldFile
	for _, f := range files {
		if f.class != classDefault || !exists(root, f.path) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(root, f.path))
		if err != nil || bytes.Equal(raw, f.content) {
			continue
		}
		out = append(out, f)
	}
	return out
}

// renderDiff is the committed file against the render in unified shape,
// the committed side first so the render reads as the change. Done in
// Go, not by a diff binary: the tool set is a declared, pinned list
// (docs/tools.md) and a presentation helper does not earn a place in it.
func renderDiff(root string, f scaffoldFile) string {
	raw, err := os.ReadFile(filepath.Join(root, f.path))
	if err != nil {
		return "  (" + err.Error() + ")\n"
	}
	return unifiedDiff(f.path+" (committed)", f.path+" (this release's render)", string(raw), string(f.content))
}

// unifiedDiff is a line diff of a against b with three lines of context,
// in the shape every reader of `diff -u` knows. A longest-common-
// subsequence table: the inputs are rendered files of a few hundred
// lines, where the quadratic table is nothing.
func unifiedDiff(aName, bName, a, b string) string {
	al, bl := splitLines(a), splitLines(b)
	n, m := len(al), len(bl)
	lcs := make([][]int, n+1)
	for i := range lcs {
		lcs[i] = make([]int, m+1)
	}
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if al[i] == bl[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else if lcs[i+1][j] >= lcs[i][j+1] {
				lcs[i][j] = lcs[i+1][j]
			} else {
				lcs[i][j] = lcs[i][j+1]
			}
		}
	}
	// One op per line: ' ' same, '-' only in a, '+' only in b.
	type op struct {
		kind byte
		line string
	}
	var ops []op
	for i, j := 0, 0; i < n || j < m; {
		switch {
		case i < n && j < m && al[i] == bl[j]:
			ops = append(ops, op{' ', al[i]})
			i++
			j++
		case i < n && (j >= m || lcs[i+1][j] >= lcs[i][j+1]):
			// A deletion before an insertion at the same point, as diff -u
			// prints them.
			ops = append(ops, op{'-', al[i]})
			i++
		default:
			ops = append(ops, op{'+', bl[j]})
			j++
		}
	}
	const context = 3
	var out strings.Builder
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", aName, bName)
	aLine, bLine := 1, 1
	for k := 0; k < len(ops); {
		if ops[k].kind == ' ' {
			aLine++
			bLine++
			k++
			continue
		}
		// A hunk: from context lines before the first change to context
		// lines after the last change that is within 2*context of it.
		start := k - context
		if start < 0 {
			start = 0
		}
		end := k
		for last := k; end < len(ops); end++ {
			if ops[end].kind != ' ' {
				last = end
			} else if end-last > 2*context {
				break
			}
		}
		stop := end
		if stop > len(ops) {
			stop = len(ops)
		}
		// Trim trailing context beyond `context` lines after the last change.
		last := k
		for x := k; x < stop; x++ {
			if ops[x].kind != ' ' {
				last = x
			}
		}
		if stop > last+1+context {
			stop = last + 1 + context
		}
		aStart, bStart := aLine, bLine
		for x := k - 1; x >= start; x-- { // the leading context is behind the counters
			aStart--
			bStart--
		}
		aCount, bCount := 0, 0
		for x := start; x < stop; x++ {
			switch ops[x].kind {
			case ' ':
				aCount++
				bCount++
			case '-':
				aCount++
			case '+':
				bCount++
			}
		}
		fmt.Fprintf(&out, "@@ -%d,%d +%d,%d @@\n", aStart, aCount, bStart, bCount)
		for x := start; x < stop; x++ {
			out.WriteByte(ops[x].kind)
			out.WriteString(ops[x].line)
			out.WriteByte('\n')
			switch ops[x].kind {
			case ' ':
				if x >= k {
					aLine++
					bLine++
				}
			case '-':
				aLine++
			case '+':
				bLine++
			}
		}
		k = stop
	}
	return out.String()
}

// splitLines is the lines of s without their newlines; a trailing
// newline ends the last line and adds none.
func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.TrimSuffix(s, "\n")
	return strings.Split(s, "\n")
}

// hostFromManifestPath is the fort a path to its manifest names:
// <estate root>/forts/<fort>.toml, from any directory of the checkout.
func hostFromManifestPath(p string) (string, error) {
	root, err := repoRoot()
	if err != nil {
		return "", err
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	host := strings.TrimSuffix(filepath.Base(abs), ".toml")
	if abs != filepath.Join(root, manifest.Path(host)) {
		return "", fmt.Errorf("%s is not a fort manifest of this estate — want %s", p, manifest.Path(host))
	}
	return host, nil
}

// scaffoldShape names the two decisions of a manifest, in the order
// the reader makes them (forts#142): the provider table says where the
// fort runs, the [cluster] table says whether it is a flux cluster.
func scaffoldShape(e manifest.Host) string {
	s := "lab VM"
	if e.Baremetal() != nil {
		s = "lab hardware"
	}
	if e.Cloud() {
		s = e.Provider
		if l := e.Linode(); l != nil {
			s += " " + l.Region + " " + l.Type
		}
	}
	if !e.IsCluster() {
		return s + ", plain fort: no cluster"
	}
	return s + ", k3s on " + e.Datastore()
}

// labGateway and labDNS are the lab LAN's own values: the gateway
// that .1 of 10.0.0.0/24 derives, and the resolvers its fort has used
// since before the block was derived (#265).
const labGateway = "10.0.0.1"

var labDNS = []string{"10.0.0.2", "8.8.8.8"}

// lanBlock fills the optional lan_* keys. An unset lan_prefix is 24.
// An unset lan_gateway is .1 of the network that ip lies in, so a
// manifest that sets only ip on another subnet gets a gateway on that
// subnet (#265). An unset lan_dns is the lab's pair on the lab network
// and the gateway elsewhere. An ip that does not parse leaves the lab
// values; the manifest loader refuses such an ip first.
func lanBlock(ip string, prefix int, gw string, dns []string) (int, string, []string) {
	if prefix == 0 {
		prefix = 24
	}
	if gw == "" {
		gw = labGateway
		if a, err := netip.ParseAddr(ip); err == nil && a.Is4() {
			if p, err := a.Prefix(prefix); err == nil {
				gw = p.Addr().Next().String()
			}
		}
	}
	if len(dns) == 0 {
		if gw == labGateway {
			dns = labDNS
		} else {
			dns = []string{gw}
		}
	}
	return prefix, gw, dns
}

// renderScaffold is the pure half: the manifests → files.
func renderScaffold(host string, entry manifest.Host, est estate.Estate) ([]scaffoldFile, error) {
	view := hostView{
		RepoURL:       est.RepoGit(),
		Anonymous:     est.Anonymous(),
		MeshInterface: est.InterfaceName(),
		Zone:          est.ZoneName(),
		Estate:        est.Name,
		Hostname:      host,
		MeshIP:        entry.MeshIP,
		StateVersion:  "25.11",
		Datastore:     entry.Datastore(),
		Cloud:         entry.Cloud(),
		Provider:      entry.Provider,
		Plain:         !entry.IsCluster(),
		AuditLogging:  entry.AuditLogging(),
		Links:         linkViews(entry),
	}
	view.LanPrefix, view.LanGateway, view.LanDNS = lanBlock("", 0, "", nil)
	// The lab LAN block, from whichever lab table the host carries.
	lan := func(ip string, prefix int, gw string, dns []string) {
		view.IP = ip
		view.LanPrefix, view.LanGateway, view.LanDNS = lanBlock(ip, prefix, gw, dns)
	}
	if l := entry.Libvirt(); l != nil {
		lan(l.IP, l.LanPrefix, l.LanGateway, l.LanDNS)
	}
	if b := entry.Baremetal(); b != nil {
		lan(b.IP, b.LanPrefix, b.LanGateway, b.LanDNS)
		view.Baremetal, view.MAC = true, b.MAC
	}
	if l := entry.Linode(); l != nil {
		view.Region, view.InstanceType = l.Region, l.Type
	}
	if entry.StateVersion != "" {
		view.StateVersion = entry.StateVersion
	}
	if view.MeshIP == "" {
		// cluster-vars.yaml's MESH_IP is mandatory (#99): every fort is a
		// mesh member — a hardened host without mesh_ip has no login path
		// at all. (manifest.Validate says so first; this covers hosts built
		// in memory.)
		return nil, fmt.Errorf("%s: mesh_ip is required — every fort is a mesh member", host)
	}

	tpl, err := template.ParseFS(scaffoldTemplates, "templates/scaffold/*.gotpl", "templates/scaffold/flux/*.gotpl")
	if err != nil {
		return nil, err
	}
	render := func(name string) ([]byte, error) {
		var b bytes.Buffer
		err := tpl.ExecuteTemplate(&b, name, view)
		return b.Bytes(), err
	}
	hostTpl, hostNote := "host-default.nix.gotpl", "lab VM shape (qcow runtime, static LAN)"
	if view.Baremetal {
		hostNote = "lab hardware shape (baremetal runtime, static LAN"
		if view.MAC != "" {
			hostNote += " by MAC"
		}
		hostNote += ")"
	}
	if view.Cloud {
		hostTpl, hostNote = "host-cloud.nix.gotpl", "cloud shape (linode runtime, no LAN, zram)"
	}
	if view.Plain {
		// The plain shape on every provider (forts#142): one template,
		// the runtime import and the LAN block branched on the provider
		// table, exactly as the cluster shapes branch.
		runtime := "qcow runtime, static LAN"
		switch {
		case view.Cloud:
			runtime = "linode runtime, no LAN"
		case view.Baremetal:
			runtime = "baremetal runtime, static LAN"
			if view.MAC != "" {
				runtime += " by MAC"
			}
		}
		hostTpl, hostNote = "host-plain.nix.gotpl", "plain fort shape ("+runtime+", the ops account + the ops verbs; no k3s/flux)"
	}
	hostDir := filepath.Join("nixos/hosts", host)
	type planned struct {
		path, tpl, note string
		class           renderClass
	}
	plan := []planned{
		{filepath.Join(hostDir, "default.nix"), hostTpl, hostNote, classOwned},
		{filepath.Join(hostDir, "secrets.nix"), "secrets.nix.gotpl", "sops-nix wiring (host key → age)", classOwned},
	}
	if view.Plain {
		// No fleet surface: no cluster dir, no apps root, no canary home.
		// Anything the estate runs on the fort is the estate's to scrape.
		var out []scaffoldFile
		for _, p := range plan {
			b, err := render(p.tpl)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", p.tpl, err)
			}
			out = append(out, withLinksEdit(scaffoldFile{path: p.path, content: b, note: p.note, class: p.class}, p.tpl, entry))
		}
		return out, nil
	}
	// The classes (renderClass): the flux cluster files and the battery's
	// two objects are ◆ defaults — the committed ones are byte-identical to
	// a fresh render, and the tests say so; cluster-vars and the two
	// kustomizations are ○ anchored — the files add and a layer's scaffold
	// append to; the host files above are ● the estate's.
	clusters := filepath.Join("flux/clusters", host)
	plan = append(plan,
		planned{filepath.Join(clusters, "flux-system/flux-operator.yaml"), "flux-operator.yaml.gotpl", "", classDefault},
		planned{filepath.Join(clusters, "flux-system/flux-instance.yaml"), "flux-instance.yaml.gotpl", "sync path flux/clusters/" + host, classDefault},
		planned{filepath.Join(clusters, "flux-system/kustomization.yaml"), "flux-system-kustomization.yaml.gotpl", "", classDefault},
		planned{filepath.Join(clusters, "cluster-vars.yaml"), "cluster-vars.yaml.gotpl", "CLUSTER_NAME " + host + ", ESTATE_NAME " + view.Estate + ", MESH_IP " + view.MeshIP, classAnchored},
		planned{filepath.Join(clusters, "infrastructure.yaml"), "infrastructure.yaml.gotpl", "infra-controllers + infrastructure (shared layer)", classDefault},
		planned{filepath.Join(clusters, "apps.yaml"), "apps.yaml.gotpl", "→ flux/apps/" + host, classDefault},
		planned{filepath.Join("flux/apps", host, "kustomization.yaml"), "apps-kustomization.yaml.gotpl", "root list: sops-canary (listed, absent until fort mint), gateway", classAnchored},
		planned{filepath.Join("flux/apps", host, "gateway/gateway.yaml"), "gateway.yaml.gotpl", "the Gateway, http listener only; fort add appends a listener per app", classDefault},
		planned{filepath.Join("flux/apps", host, "gateway/redirect-https.yaml"), "gateway-redirect-https.yaml.gotpl", "catch-all http→https 301", classDefault},
		planned{filepath.Join("flux/apps", host, "gateway/kustomization.yaml"), "gateway-kustomization.yaml.gotpl", "gateway.yaml, redirect-https.yaml; fort add appends the certificates and the listener patches", classAnchored},
	)
	var out []scaffoldFile
	for _, p := range plan {
		b, err := render(p.tpl)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p.tpl, err)
		}
		f := withLinksEdit(scaffoldFile{path: p.path, content: b, note: p.note, class: p.class}, p.tpl, entry)
		if p.tpl == "cluster-vars.yaml.gotpl" {
			// A cluster scaffolded before ESTATE_NAME existed (forts#50)
			// gains the line: the shared layer references it, and flux's
			// strict envsubst fails the whole layer without it. The one
			// key scaffold adds to an existing cluster-vars; the rest of
			// the file stays the estate's (a layer's variable is its own edit,
			// docs/init.md).
			f.edit = func(s string) (string, error) {
				return ensureClusterVar(s, "ESTATE_NAME", view.Estate)
			}
			f.editNote = "+ ESTATE_NAME " + view.Estate
		}
		if p.tpl == "apps-kustomization.yaml.gotpl" {
			// An apps root from before the battery moved to scaffold
			// gains its entry; one that lists it — whatever else it
			// lists — is kept as it is.
			f.edit = func(s string) (string, error) {
				if listsItem(s, "gateway") {
					return s, nil
				}
				return appendListItem(s, "resources", "gateway")
			}
			f.editNote = "+ gateway (the battery, rendered beside it)"
		}
		out = append(out, f)
	}
	return out, nil
}

// withLinksEdit: a host file whose manifest declares links is appended
// to when it exists (the links module imported, one block per link not
// yet set) — a hub is an existing host when it gains a link, and
// scaffold never overwrites a host file. A fresh render carries the
// blocks already (links.nix.gotpl); a host with no links is untouched.
func withLinksEdit(f scaffoldFile, tpl string, entry manifest.Host) scaffoldFile {
	if !strings.HasPrefix(tpl, "host-") || len(entry.Links) == 0 {
		return f
	}
	f.edit = func(s string) (string, error) { return ensureLinks(s, entry) }
	f.editNote = "+ sfi.links." + strings.Join(entry.LinkNames(), ", sfi.links.") + " (from [links] in the manifest)"
	return f
}

func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("not inside a git checkout — run fort from an estate (docs/init.md)")
		}
		dir = parent
	}
}
