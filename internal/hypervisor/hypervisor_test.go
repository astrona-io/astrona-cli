package hypervisor

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"astrona/internal/config"
	"astrona/internal/ui"
)

func TestNormalizeArch(t *testing.T) {
	cases := map[string]string{
		"x86_64":  "x86_64",
		"amd64":   "x86_64",
		"aarch64": "aarch64",
		"arm64":   "aarch64",
		"AARCH64": "aarch64",
	}

	for in, want := range cases {
		if got := normalizeArch(in); got != want {
			t.Errorf("normalizeArch(%q) = %q, want %q", in, got, want)
		}
	}

	// An unset arch resolves to *this host's own* architecture, not a fixed
	// default — see normalizeArch's doc comment.
	if got, want := normalizeArch(""), normalizeArch(runtime.GOARCH); got != want {
		t.Errorf("normalizeArch(\"\") = %q, want host arch %q", got, want)
	}
}

func TestOciArchName(t *testing.T) {
	cases := map[string]string{
		"x86_64":  "amd64",
		"aarch64": "arm64",
	}

	for in, want := range cases {
		if got := ociArchName(in); got != want {
			t.Errorf("ociArchName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCacheSlug(t *testing.T) {
	cases := map[string]string{
		"ghcr.io/astrona-io/ubuntu-qcow2-image:24.04-base-arm64": "ubuntu-qcow2-image-24.04-base-arm64",
		"ghcr.io/astrona-io/ubuntu-24.04-server-docker:arm64":    "ubuntu-24.04-server-docker-arm64",
		"https://example.com/images/debian-12.qcow2":             "debian-12.qcow2",
		"":    "image",
		"///": "image",
	}

	for in, want := range cases {
		if got := cacheSlug(in); got != want {
			t.Errorf("cacheSlug(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestQEMUStateDirStaysInBaseDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	dir, err := qemuStateDir("astro-lab-vm1")
	if err != nil {
		t.Fatalf("valid name: %v", err)
	}
	if want := filepath.Join(home, ".astrona", "qemu", "astro-lab-vm1"); dir != want {
		t.Errorf("dir = %q, want %q", dir, want)
	}

	for _, name := range []string{"", "..", "astro-x/../../../Documents", "../x", "a/b", "a,b"} {
		if dir, err := qemuStateDir(name); err == nil {
			t.Errorf("qemuStateDir(%q) = %q, want error", name, dir)
		}
		if _, err := ConsoleLogPath(name); err == nil {
			t.Errorf("ConsoleLogPath(%q): want error", name)
		}
		if StateExists(name) {
			t.Errorf("StateExists(%q) = true", name)
		}
	}
	// Nothing was created outside the qemu base dir.
	if _, err := os.Stat(filepath.Join(home, "Documents")); !os.IsNotExist(err) {
		t.Errorf("escaped dir created: %v", err)
	}
}

func TestCachedImagePathIncludesSlugAndHash(t *testing.T) {
	t.Setenv("HOME", t.TempDir())

	path, err := cachedImagePath("ghcr.io/astrona-io/ubuntu-qcow2-image:24.04-base-arm64", "sha256", "015b0dd5ac43c07e2579c29af7858ce811d204986e399f736111c3c6cc48768f")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	name := filepath.Base(path)
	if !strings.HasPrefix(name, "ubuntu-qcow2-image-24.04-base-arm64-sha256-") {
		t.Errorf("got %q, want prefix ubuntu-qcow2-image-24.04-base-arm64-sha256-", name)
	}
	if !strings.HasSuffix(name, "015b0dd5ac43.qcow2") {
		t.Errorf("got %q, want 12-char hash suffix 015b0dd5ac43.qcow2", name)
	}
}

func TestResolveChecksum(t *testing.T) {
	t.Run("single checksum", func(t *testing.T) {
		got, err := resolveChecksum(config.QEMUImageSource{Checksum: "sha256:abc"}, "arm64")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "sha256:abc" {
			t.Errorf("got %q, want sha256:abc", got)
		}
	})

	t.Run("checksums map keyed by arch", func(t *testing.T) {
		img := config.QEMUImageSource{Checksums: map[string]string{"amd64": "sha256:amd", "arm64": "sha256:arm"}}
		got, err := resolveChecksum(img, "arm64")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "sha256:arm" {
			t.Errorf("got %q, want sha256:arm", got)
		}
	})

	t.Run("checksums map missing arch entry errors", func(t *testing.T) {
		img := config.QEMUImageSource{Checksums: map[string]string{"amd64": "sha256:amd"}}
		if _, err := resolveChecksum(img, "arm64"); err == nil {
			t.Fatal("expected error for missing arch entry")
		}
	})

	t.Run("both checksum and checksums errors", func(t *testing.T) {
		img := config.QEMUImageSource{Checksum: "sha256:abc", Checksums: map[string]string{"arm64": "sha256:arm"}}
		if _, err := resolveChecksum(img, "arm64"); err == nil {
			t.Fatal("expected error when both checksum and checksums are set")
		}
	})

	t.Run("neither checksum nor checksums means unverified, not an error", func(t *testing.T) {
		got, err := resolveChecksum(config.QEMUImageSource{}, "arm64")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != "" {
			t.Errorf("got %q, want empty string (unverified)", got)
		}
	})
}

func TestParseChecksum(t *testing.T) {
	algo, digest, err := parseChecksum("sha256:ABCDEF")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if algo != "sha256" || digest != "abcdef" {
		t.Errorf("got algo=%q digest=%q", algo, digest)
	}

	if _, _, err := parseChecksum("md5:abcdef"); err == nil {
		t.Error("expected error for unsupported algorithm")
	}

	if _, _, err := parseChecksum("nocolonhere"); err == nil {
		t.Error("expected error for malformed checksum")
	}
}

func TestVerifyChecksum(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.bin")
	if err := os.WriteFile(path, []byte("hello world"), 0600); err != nil {
		t.Fatal(err)
	}

	// sha256("hello world")
	const wantHex = "b94d27b9934d3e08a52e52d7da7dabfac484efe37a5380ee9088f7ace2efcde9"

	if err := verifyChecksum(path, wantHex); err != nil {
		t.Errorf("expected checksum match, got error: %v", err)
	}

	if err := verifyChecksum(path, "0000000000000000000000000000000000000000000000000000000000000000"); err == nil {
		t.Error("expected checksum mismatch to error")
	}

	if _, err := os.Stat(path); err != nil {
		t.Errorf("verifyChecksum must never delete the file it checks: %v", err)
	}
}

// TestAcquireBaseImageWithoutChecksumIsUnverifiedNotAnError locks in the
// maintainer's explicit choice to make checksum verification optional: a
// "file" source with no checksum set must still succeed (not error), since
// resolveChecksum treats an unset checksum as "boot unverified", never as a
// validation failure.
func TestAcquireBaseImageWithoutChecksumIsUnverifiedNotAnError(t *testing.T) {
	requireQEMUImg(t)

	dir := t.TempDir()
	imgPath := filepath.Join(dir, "base.qcow2")
	os.WriteFile(imgPath, []byte("not a real image"), 0600)

	path, _, err := acquireBaseImage(config.QEMUImageSource{Type: "file", Source: "base.qcow2"}, dir, dir, "x86_64", io.Discard, ui.Discard())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if path != imgPath {
		t.Errorf("got path %q, want %q", path, imgPath)
	}
}

func TestAcquireBaseImageChecksumMismatchStillFails(t *testing.T) {
	requireQEMUImg(t)

	dir := t.TempDir()
	imgPath := filepath.Join(dir, "base.qcow2")
	os.WriteFile(imgPath, []byte("not a real image"), 0600)

	_, _, err := acquireBaseImage(config.QEMUImageSource{Type: "file", Source: "base.qcow2", Checksum: "sha256:0000000000000000000000000000000000000000000000000000000000000000"}, dir, dir, "x86_64", io.Discard, ui.Discard())
	if err == nil {
		t.Fatal("expected error when a set checksum doesn't match")
	}
}

func TestFindQcow2InPull(t *testing.T) {
	t.Run("single match with no wantFile", func(t *testing.T) {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "only.qcow2"), nil, 0600)

		got, err := findQcow2InPull(dir, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != filepath.Join(dir, "only.qcow2") {
			t.Errorf("got %q, want only.qcow2", got)
		}
	})

	t.Run("ambiguous falls back to image.qcow2 when present", func(t *testing.T) {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "variant-a.qcow2"), nil, 0600)
		os.WriteFile(filepath.Join(dir, "image.qcow2"), nil, 0600)
		os.WriteFile(filepath.Join(dir, "variant-b.qcow2"), nil, 0600)

		got, err := findQcow2InPull(dir, "")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != filepath.Join(dir, "image.qcow2") {
			t.Errorf("got %q, want image.qcow2 fallback", got)
		}
	})

	t.Run("ambiguous with no image.qcow2 errors, never guesses", func(t *testing.T) {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "variant-a.qcow2"), nil, 0600)
		os.WriteFile(filepath.Join(dir, "variant-b.qcow2"), nil, 0600)

		_, err := findQcow2InPull(dir, "")
		if err == nil {
			t.Fatal("expected error when ambiguous and no image.qcow2 present")
		}
		if !strings.Contains(err.Error(), "image.file") {
			t.Errorf("expected error to mention image.file, got: %v", err)
		}
	})

	t.Run("explicit wantFile always wins over image.qcow2", func(t *testing.T) {
		dir := t.TempDir()
		os.WriteFile(filepath.Join(dir, "image.qcow2"), nil, 0600)
		os.WriteFile(filepath.Join(dir, "picked.qcow2"), nil, 0600)

		got, err := findQcow2InPull(dir, "picked.qcow2")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got != filepath.Join(dir, "picked.qcow2") {
			t.Errorf("got %q, want picked.qcow2", got)
		}
	})
}

func TestPickFreePort(t *testing.T) {
	port, err := pickFreePort()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if port <= 0 || port > 65535 {
		t.Errorf("got implausible port %d", port)
	}
}

func TestProcessAlive(t *testing.T) {
	if !ProcessAlive(os.Getpid()) {
		t.Error("expected current process to be alive")
	}
	if ProcessAlive(0) {
		t.Error("expected pid 0 to be reported not alive")
	}
}

// requireQEMUImg skips a test if qemu-img isn't on PATH — CI/dev machines
// without qemu installed shouldn't fail the whole suite over these.
func requireQEMUImg(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("qemu-img"); err != nil {
		t.Skip("qemu-img not found in PATH, skipping")
	}
}

func TestCreateOverlayDisk(t *testing.T) {
	requireQEMUImg(t)

	dir := t.TempDir()
	basePath := filepath.Join(dir, "base.qcow2")

	create := exec.Command("qemu-img", "create", "-f", "qcow2", basePath, "16M")
	if out, err := create.CombinedOutput(); err != nil {
		t.Fatalf("failed to create test base image: %v\n%s", err, out)
	}

	overlayPath, err := createOverlayDisk(basePath, dir, 0, io.Discard, ui.Discard())
	if err != nil {
		t.Fatalf("createOverlayDisk failed: %v", err)
	}

	if _, err := os.Stat(overlayPath); err != nil {
		t.Errorf("expected overlay disk to exist: %v", err)
	}
}

func TestGenerateEphemeralSSHKeyAndCloudInitSeed(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not found in PATH, skipping")
	}

	dir := t.TempDir()

	privKeyPath, pubKey, err := generateEphemeralSSHKey(dir, studentKeyFilename, io.Discard)
	if err != nil {
		t.Fatalf("generateEphemeralSSHKey failed: %v", err)
	}

	info, err := os.Stat(privKeyPath)
	if err != nil {
		t.Fatalf("expected private key to exist: %v", err)
	}
	if info.Mode().Perm() != 0600 {
		t.Errorf("expected private key perms 0600, got %v", info.Mode().Perm())
	}
	if pubKey == "" {
		t.Error("expected non-empty public key")
	}

	if _, _, err := isoBuildCommand(dir, []string{"x", "y"}, filepath.Join(dir, "seed.iso")); err != nil {
		t.Skip("no ISO build tool found in PATH, skipping cloud-init seed test")
	}

	isoPath, err := buildCloudInitSeed(dir, "qemu-basics-01", pubKey, pubKey, false, "52:54:00:00:00:00", nil, nil, io.Discard)
	if err != nil {
		t.Fatalf("buildCloudInitSeed failed: %v", err)
	}

	if _, err := os.Stat(isoPath); err != nil {
		t.Errorf("expected seed ISO to exist: %v", err)
	}

	// The seed ISO's source directory must contain only user-data/meta-data,
	// never the private key or anything else in stateDir.
	seedSrcDir := filepath.Join(dir, "cidata-src")
	entries, err := os.ReadDir(seedSrcDir)
	if err != nil {
		t.Fatalf("failed to read seed source dir: %v", err)
	}
	if len(entries) != 2 {
		t.Errorf("expected exactly 2 files (user-data, meta-data) in seed source dir, got %d", len(entries))
	}

	// Read user-data and verify password auth is disabled
	dataBytes, err := os.ReadFile(filepath.Join(seedSrcDir, "user-data"))
	if err != nil {
		t.Fatalf("failed to read user-data: %v", err)
	}
	dataStr := string(dataBytes)
	if !strings.Contains(dataStr, "ssh_pwauth: false") {
		t.Errorf("expected ssh_pwauth: false, got: %s", dataStr)
	}
	if !strings.Contains(dataStr, "lock_passwd: true") {
		t.Errorf("expected lock_passwd: true, got: %s", dataStr)
	}

	// Build with passwordAuth = true
	_, err = buildCloudInitSeed(dir, "qemu-basics-01", pubKey, pubKey, true, "52:54:00:00:00:00", nil, nil, io.Discard)
	if err != nil {
		t.Fatalf("buildCloudInitSeed with passwordAuth=true failed: %v", err)
	}
	dataBytes, err = os.ReadFile(filepath.Join(seedSrcDir, "user-data"))
	if err != nil {
		t.Fatalf("failed to read user-data: %v", err)
	}
	dataStr = string(dataBytes)
	if !strings.Contains(dataStr, "ssh_pwauth: true") {
		t.Errorf("expected ssh_pwauth: true, got: %s", dataStr)
	}
	if !strings.Contains(dataStr, "lock_passwd: false") {
		t.Errorf("expected lock_passwd: false, got: %s", dataStr)
	}
}

func TestResolveInterVMTrust(t *testing.T) {
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not found in PATH, skipping")
	}

	jumphost := config.QEMUVM{
		Name: "jumphost",
		Networks: []config.QEMUNetwork{
			{Name: "client-net", IPv4: "10.10.1.1"},
			{Name: "server-net", IPv4: "10.20.1.1"},
		},
		SSHAccess: []string{"client", "server"},
	}
	client := config.QEMUVM{
		Name:     "client",
		Networks: []config.QEMUNetwork{{Name: "client-net", IPv4: "10.10.1.10"}},
	}
	server := config.QEMUVM{
		Name:     "server",
		Networks: []config.QEMUNetwork{{Name: "server-net", IPv4: "10.20.1.10"}},
	}

	trust, err := ResolveInterVMTrust([]config.QEMUVM{jumphost, client, server})
	if err != nil {
		t.Fatalf("ResolveInterVMTrust failed: %v", err)
	}

	jh := trust["jumphost"]
	if jh.privateKey == "" {
		t.Error("expected jumphost to have a generated private key")
	}
	if jh.accessTargets["client"] != "10.10.1.10" {
		t.Errorf("expected jumphost -> client IP 10.10.1.10, got %q", jh.accessTargets["client"])
	}
	if jh.accessTargets["server"] != "10.20.1.10" {
		t.Errorf("expected jumphost -> server IP 10.20.1.10, got %q", jh.accessTargets["server"])
	}

	if len(trust["client"].extraAuthorizedKeys) != 1 {
		t.Fatalf("expected client to trust exactly 1 extra key (jumphost's), got %d", len(trust["client"].extraAuthorizedKeys))
	}
	if !strings.HasPrefix(trust["client"].extraAuthorizedKeys[0], "ssh-ed25519 ") {
		t.Errorf("expected client's trusted key to be a public ed25519 key, got %q", trust["client"].extraAuthorizedKeys[0])
	}
	if trust["client"].privateKey != "" {
		t.Error("expected client (a sshAccess target only) to have no private key of its own")
	}

	// Unknown target name.
	if _, err := ResolveInterVMTrust([]config.QEMUVM{
		{Name: "a", SSHAccess: []string{"nonexistent"}},
		{Name: "b"},
	}); err == nil {
		t.Error("expected error for sshAccess referencing an unknown vm")
	}

	// Self-reference.
	if _, err := ResolveInterVMTrust([]config.QEMUVM{
		{Name: "a", SSHAccess: []string{"a"}},
	}); err == nil {
		t.Error("expected error for sshAccess referencing itself")
	}

	// No shared network segment.
	if _, err := ResolveInterVMTrust([]config.QEMUVM{
		{Name: "a", SSHAccess: []string{"b"}, Networks: []config.QEMUNetwork{{Name: "net-a", IPv4: "10.0.1.1"}}},
		{Name: "b", Networks: []config.QEMUNetwork{{Name: "net-b", IPv4: "10.0.2.1"}}},
	}); err == nil {
		t.Error("expected error for sshAccess between VMs with no shared network segment")
	}
}

func TestDestroyQEMUVMNoStateIsNoop(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const name = "astrona-test-nonexistent-cluster-xyz"

	// qemuStateDir always MkdirAlls, so clean up the empty dir it leaves
	// behind rather than littering the real user cache dir across test runs.
	t.Cleanup(func() {
		if dir, err := qemuStateDir(name); err == nil {
			os.RemoveAll(dir)
		}
	})

	err := DestroyQEMUVM(name, ui.Discard())
	if err != nil {
		t.Errorf("expected no-op (nil error) when no state exists, got: %v", err)
	}
}

// TestCreateQEMUVMRefusesDuplicate guards against the ghost-VM bug: a repeat
// `astrona run` (no `astrona destroy` in between) must refuse rather than
// silently launching a second qemu process on top of one already running for
// the same lab and overwriting handle.json out from under it. Fakes an
// "already running" handle.json (PID = this test process, guaranteed alive)
// so the test never needs a real qemu binary — CreateQEMUVM's guard must
// fire before anything qemu-specific runs.
func TestCreateQEMUVMRefusesDuplicate(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	const name = "astrona-test-duplicate-vm-xyz"

	stateDir, err := qemuStateDir(name)
	if err != nil {
		t.Fatalf("qemuStateDir failed: %v", err)
	}
	t.Cleanup(func() { os.RemoveAll(stateDir) })

	handle := &config.QEMUHandle{
		ClusterName: name,
		PID:         os.Getpid(),
		SSHHost:     "127.0.0.1",
		SSHPort:     2222,
		SSHUser:     qemuSSHUser,
		SSHKeyPath:  filepath.Join(stateDir, "id_ed25519"),
		KnownHosts:  filepath.Join(stateDir, "known_hosts"),
		StateDir:    stateDir,
	}
	if err := writeHandleState(handle); err != nil {
		t.Fatalf("writeHandleState failed: %v", err)
	}

	_, err = CreateQEMUVM(name, name, t.TempDir(), &config.QEMUConfig{}, nil, nil, ui.Discard())
	if err == nil {
		t.Fatal("expected CreateQEMUVM to refuse launching a second VM for an already-running lab, got nil error")
	}
	if !strings.Contains(err.Error(), "already running") {
		t.Errorf("expected error to mention 'already running', got: %v", err)
	}
}

func TestCloudInitHostname(t *testing.T) {
	cases := map[string]string{
		"qemu-basics-01":                     "qemu-basics-01",
		"astro-test-ats-147-lab-010-03-01":   "astro-test-ats-147-lab-010-03-01",
		"astro-ats-143-playground-010-03-vm": "astro-ats-143-playground-010-03-vm",
		"Astro_Net.vm1":                      "astro-net-vm1",
		"--lab--":                            "lab",
		"...":                                "astrona-lab",
		"":                                   "astrona-lab",
		strings.Repeat("a", 63):              strings.Repeat("a", 63),
	}
	for in, want := range cases {
		if got := cloudInitHostname(in); got != want {
			t.Errorf("cloudInitHostname(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCloudInitHostnameLong(t *testing.T) {
	// A shared prefix of 63 chars ending in a hyphen: a plain cut would
	// leave a trailing '-' and make both VMs of the lab the same host.
	base := "astro-test-" + strings.Repeat("x", 51) + "-"
	names := []string{base + "vm1-and-a-long-suffix", base + "vm2-and-a-long-suffix", strings.Repeat("y", 200)}

	seen := map[string]string{}
	for _, in := range names {
		got := cloudInitHostname(in)
		if len(got) > 63 {
			t.Errorf("cloudInitHostname(%q) = %q: %d chars, want at most 63", in, got, len(got))
		}
		if strings.HasSuffix(got, "-") || strings.HasPrefix(got, "-") || strings.Contains(got, "--") {
			t.Errorf("cloudInitHostname(%q) = %q: not a clean RFC 1123 label", in, got)
		}
		if got != cloudInitHostname(in) {
			t.Errorf("cloudInitHostname(%q) is not deterministic", in)
		}
		if other, dup := seen[got]; dup {
			t.Errorf("cloudInitHostname(%q) and (%q) both = %q", in, other, got)
		}
		seen[got] = in
	}
}

// exitErr runs a shell that exits with code, for a real *exec.ExitError.
func exitErr(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	if err == nil {
		t.Fatalf("sh exit %d returned no error", code)
	}
	return err
}

func TestCloudInitWaitResult(t *testing.T) {
	degraded := "status: done\nextended_status: degraded done\nboot_status_code: enabled-by-generator\n" +
		"errors: []\nrecoverable_errors:\nWARNING:\n\t- Failed to set the hostname to astro-ats-143-lab-010-02-01\n"

	if warn, err := cloudInitWaitResult("status: done\n", nil); err != nil || warn != "" {
		t.Errorf("exit 0: got (%q, %v), want ready with no warning", warn, err)
	}

	warn, err := cloudInitWaitResult(degraded, exitErr(t, 2))
	if err != nil {
		t.Fatalf("exit 2, status done: got error %v, want ready", err)
	}
	if !strings.HasPrefix(warn, "recoverable_errors:") || !strings.Contains(warn, "Failed to set the hostname") {
		t.Errorf("exit 2, status done: warning = %q, want the recoverable errors", warn)
	}

	if warn, err := cloudInitWaitResult("status: done\n", exitErr(t, 2)); err != nil || warn == "" {
		t.Errorf("exit 2 without details: got (%q, %v), want ready with a warning", warn, err)
	}

	for name, out := range map[string]string{"running": "status: running\n", "empty": ""} {
		if _, err := cloudInitWaitResult(out, exitErr(t, 2)); err == nil {
			t.Errorf("exit 2, %s: got ready, want not ready", name)
		}
	}

	if _, err := cloudInitWaitResult("status: error\n", exitErr(t, 1)); err == nil {
		t.Error("exit 1 (critical error): got ready, want not ready")
	}
	if _, err := cloudInitWaitResult("status: done\n", exitErr(t, 255)); err == nil {
		t.Error("exit 255 (ssh failed): got ready, want not ready")
	}
	if _, err := cloudInitWaitResult("status: done\n", errors.New("context deadline exceeded")); err == nil {
		t.Error("non-exit error: got ready, want not ready")
	}
}
