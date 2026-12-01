package hypervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"astrona/internal/apphome"
	"astrona/internal/config"
	"astrona/internal/sshopts"
	"astrona/internal/ui"
)

// qemuExtraDiskSpec is the resolved (defaulted, validated, on-disk) form of
// a config.QEMUExtraDisk that buildQEMUArgs consumes — mirrors how overlayPath is
// the resolved form of config.QEMUConfig.Image/DiskSizeGB.
type qemuExtraDiskSpec struct {
	Path   string
	Format string
	Serial string
}

// QEMUNetworkSpec is the resolved (validated, port/role/MAC-derived) form of
// one VM's config.QEMUNetwork entry that buildQEMUArgs and buildCloudInitSeed
// consume — see ResolveNetworkTopology.
type QEMUNetworkSpec struct {
	Name string
	IP   string // guest-side static CIDR address — the VM's authored bare ipv4: plus the segment's declared prefix length, combined by ResolveNetworkTopology
	Port int    // shared loopback TCP port both VMs on this segment rendezvous on
	Role string // "listen" | "connect" — see ResolveNetworkTopology
	MAC  string
}

const qemuSSHUser = "student"

// adminSSHUser is a second, dedicated superuser account the Astrona CLI
// itself uses to run init/bootstrap/testing/teardown scripts (see
// sshExecutorFor in internal/runtime/runtime.go) — kept independent of
// qemuSSHUser so a lab can lock down the human-facing student account
// (drop its sudo, disable password auth, etc.) later without breaking the
// CLI's own automation. It authenticates with its own ephemeral keypair
// (see adminKeyFilename) and is never used for `astrona ssh`.
const adminSSHUser = "astrona"

const (
	studentKeyFilename = "id_ed25519"
	adminKeyFilename   = "id_ed25519_admin"
)

// maxQEMUImageDownloadBytes bounds a downloaded VM base image. Generous
// compared to maxScriptDownloadBytes since real cloud images run several
// GB, but still bounded rather than unlimited — checksum verification
// happens after the download completes, so this caps how much an
// untrusted URL can make the CLI write to disk before that check runs.
const maxQEMUImageDownloadBytes = 20 * 1024 * 1024 * 1024

// QEMUBaseDir returns (creating if needed) ~/.astrona/qemu — the parent of
// every lab's per-VM state dir. A visible dotdir under $HOME rather than
// os.UserCacheDir() (macOS: ~/Library/Caches/astrona, easy to lose track of
// or have silently swept by a cache-cleaning tool) since this holds live,
// load-bearing state — a running VM's ephemeral SSH key and its only handle
// — not disposable cache data. Also what `astrona list` scans to enumerate
// every qemu lab, running or not.
func QEMUBaseDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to resolve user home dir: %w", err)
	}

	dir := filepath.Join(home, apphome.Name(), "qemu")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("failed to create qemu base dir '%s': %w", dir, err)
	}

	return dir, nil
}

// qemuStateDir returns (creating if needed) the per-lab directory that holds
// everything about one qemu VM: overlay disk, cloud-init seed, ephemeral SSH
// key, known_hosts, pidfile, and the persisted config.QEMUHandle. 0700 because it
// holds an SSH private key.
func qemuStateDir(clusterName string) (string, error) {
	base, err := QEMUBaseDir()
	if err != nil {
		return "", err
	}

	dir, err := labDirWithin(base, clusterName)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("failed to create qemu state dir '%s': %w", dir, err)
	}

	return dir, nil
}

// labDirWithin joins clusterName onto base, refusing a name that isn't a
// single safe path component or a result that isn't strictly inside base.
// Defence in depth: LoadLabConfig already validates the names, but this
// dir is later os.RemoveAll'd by DestroyQEMUVM.
func labDirWithin(base, clusterName string) (string, error) {
	if err := config.ValidateName(clusterName); err != nil {
		return "", fmt.Errorf("qemu lab name: %w", err)
	}
	dir := filepath.Join(base, clusterName)
	rel, err := filepath.Rel(base, dir)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.ContainsRune(rel, filepath.Separator) {
		return "", fmt.Errorf("qemu state dir for '%s' escapes '%s'", clusterName, base)
	}
	return dir, nil
}

// ConsoleLogPath is where clusterName's VM writes its serial console
// (removed with the rest of its state dir on teardown). Doesn't create
// anything.
func ConsoleLogPath(clusterName string) (string, error) {
	base, err := QEMUBaseDir()
	if err != nil {
		return "", err
	}
	dir, err := labDirWithin(base, clusterName)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "console.log"), nil
}

// normalizeArch maps the handful of spellings a lab author might write to
// the arch name qemu-system-<arch> and Go's runtime.GOARCH both use. An
// empty arch (config.QEMUConfig.Arch not set at all) resolves to *this host's own*
// architecture — via runtime.GOARCH, which already uses the "amd64"/"arm64"
// spelling this recurses into — rather than a fixed default, so an
// unspecified arch boots natively-accelerated (hvf/kvm) on whichever
// machine astrona happens to run on instead of silently defaulting to
// x86_64 and falling back to slow TCG emulation on an arm64 dev machine.
func normalizeArch(arch string) string {
	switch strings.ToLower(arch) {
	case "":
		return normalizeArch(runtime.GOARCH)
	case "x86_64", "amd64":
		return "x86_64"
	case "aarch64", "arm64":
		return "aarch64"
	default:
		return strings.ToLower(arch)
	}
}

// ociArchName maps astrona's internal qemu arch spelling (normalizeArch's
// output: "x86_64"/"aarch64") to the "amd64"/"arm64" spelling OCI
// registries, image tags, and Docker/Go tooling actually use. This is what
// the "{ARCH}" template variable in config.QEMUImageSource.Source/File resolves
// to — never astrona's own "x86_64"/"aarch64" spelling.
func ociArchName(normalizedArch string) string {
	switch normalizedArch {
	case "x86_64":
		return "amd64"
	case "aarch64":
		return "arm64"
	default:
		return normalizedArch
	}
}

// DetectQEMUBinary finds qemu-system-<arch> on PATH for the requested guest
// architecture.
func DetectQEMUBinary(arch string) (string, error) {
	bin := "qemu-system-" + normalizeArch(arch)

	path, err := exec.LookPath(bin)
	if err != nil {
		return "", fmt.Errorf("%s not found in PATH: %w", bin, err)
	}

	return path, nil
}

// DetectAccelerator picks the fastest available accelerator for the
// requested guest arch on this host: HVF on macOS or KVM on Linux, but only
// when the guest arch matches the host arch (hardware acceleration cannot
// cross architectures) — otherwise falls back to the TCG software emulator
// and prints a warning, since that's a real, user-visible performance cliff.
func DetectAccelerator(arch string, rep *ui.Reporter) string {
	target := normalizeArch(arch)
	hostArch := normalizeArch(runtime.GOARCH)

	if target != hostArch {
		rep.Warn("guest arch '%s' differs from host arch '%s': falling back to software emulation (tcg), this will be slow", target, hostArch)
		return "tcg"
	}

	switch runtime.GOOS {
	case "darwin":
		return "hvf"
	case "linux":
		if _, err := os.Stat("/dev/kvm"); err == nil {
			return "kvm"
		}
		rep.Warn("/dev/kvm not available: falling back to software emulation (tcg), this will be slow")
		return "tcg"
	default:
		rep.Warn("no known accelerator for this OS: falling back to software emulation (tcg), this will be slow")
		return "tcg"
	}
}

// resolveChecksum picks which checksum acquireBaseImage should verify
// against: the single Checksum field, or — when Source/File is
// arch-templated — Checksums keyed by ociArch. At most one of
// Checksum/Checksums may be set; if neither is set, resolveChecksum returns
// "" (no error) and acquireBaseImage boots the image unverified — see its
// doc comment for the tradeoff this accepts. If Checksums *is* set but has
// no entry for ociArch, that's still a hard error (not treated as "unset")
// — the lab author opted into per-arch pinning, just not for this one, and
// silently falling back to unverified there would be a more surprising
// failure mode than just saying so.
func resolveChecksum(img config.QEMUImageSource, ociArch string) (string, error) {
	hasSingle := strings.TrimSpace(img.Checksum) != ""
	hasMap := len(img.Checksums) > 0

	switch {
	case hasSingle && hasMap:
		return "", fmt.Errorf("qemu image '%s' sets both checksum and checksums — use exactly one", img.Source)
	case hasSingle:
		return img.Checksum, nil
	case hasMap:
		cs, ok := img.Checksums[ociArch]
		if !ok {
			keys := make([]string, 0, len(img.Checksums))
			for k := range img.Checksums {
				keys = append(keys, k)
			}
			return "", fmt.Errorf("qemu image '%s' has no checksums entry for arch '%s' (have: %v)", img.Source, ociArch, keys)
		}
		return cs, nil
	default:
		return "", nil
	}
}

// parseChecksum splits "sha256:<hex>" into its algorithm and hex digest.
// Only sha256 is supported today — deliberately not extensible to weaker
// algorithms.
func parseChecksum(checksum string) (algo, hexDigest string, err error) {
	parts := strings.SplitN(checksum, ":", 2)
	if len(parts) != 2 {
		return "", "", fmt.Errorf("invalid checksum format '%s': expected '<algo>:<hex>', e.g. 'sha256:abcd...'", checksum)
	}

	algo = strings.ToLower(parts[0])
	if algo != "sha256" {
		return "", "", fmt.Errorf("unsupported checksum algorithm '%s': only sha256 is supported", algo)
	}

	return algo, strings.ToLower(strings.TrimSpace(parts[1])), nil
}

// verifyChecksum reads path and compares its sha256 against expectedHex. It
// never mutates or deletes path itself — the caller decides what to clean up
// (a downloaded temp file vs. a user's own local image file).
func verifyChecksum(path, expectedHex string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("failed to open '%s' for checksum verification: %w", path, err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("failed to read '%s' for checksum verification: %w", path, err)
	}

	actualHex := hex.EncodeToString(h.Sum(nil))
	if actualHex != expectedHex {
		return fmt.Errorf("checksum mismatch for qemu base image '%s': expected %s, got %s (refusing to boot an unverified image)", path, expectedHex, actualHex)
	}

	return nil
}

// acquireBaseImage resolves a config.QEMUImageSource to a local file path (joining
// relative "file" sources against baseDir, downloading "url" sources via the
// same downloadToTemp helper scripts.go uses, or pulling "oci" sources via
// `oras pull`). The returned cleanup only ever removes a downloaded/pulled
// temp path that isn't also the persistent cache — a user's own local base
// image, and any image now living in the checksum cache, is never deleted,
// even on a checksum mismatch of some *other* file.
//
// Checksum verification (via resolveChecksum) is optional, not mandatory —
// a deliberate choice by this project's maintainer, made with the
// supply-chain tradeoff explained (a VM base image is a full bootable OS;
// an unverified one trusts whatever the source currently serves, with no
// protection against it changing later). An unset checksum prints a
// `[WARN]` every time rather than silently booting an unverified image with
// no trace. It's still cached — see unverifiedCacheHit — just keyed by
// source and kept fresh by a cheap online check instead of by content
// address, since there's no checksum to address by. Setting a checksum
// still gets exactly the same enforcement as before, cached the same way as
// always (content-addressed, re-verified on every hit).
func acquireBaseImage(img config.QEMUImageSource, baseDir, stateDir, hostArch string, out io.Writer, rep *ui.Reporter) (string, func(), error) {
	path, cleanup, err := acquireBaseImageUnchecked(img, baseDir, stateDir, hostArch, out, rep)
	if err != nil {
		return path, cleanup, err
	}

	if err := rejectEmbeddedBackingFile(path); err != nil {
		cleanup()
		return "", func() {}, err
	}

	return path, cleanup, nil
}

// rejectEmbeddedBackingFile refuses any base image that is itself a qcow2
// delta/overlay (declares its own backing file) rather than a flattened,
// self-contained image. Two reasons, not one: (1) correctness — a delta
// references a file that almost certainly doesn't exist on this machine
// (it was some publisher's local build artifact), so qemu fails opening it
// with a confusing "Could not open backing file" error deep inside
// createOverlayDisk instead of a clear one here; (2) security — nothing
// upstream of this point verifies a pulled/downloaded qcow2's own internal
// backing-file reference, and a relative one resolves against this image's
// *own* directory (~/.astrona/cache/images on this machine). A malicious or
// compromised source could otherwise point it at another file that happens
// to exist there, and qemu would silently boot from that file's contents
// instead of the image the user thinks they fetched. Checksum verification
// (resolveChecksum) only covers the top-level file's bytes, not what it
// chains to — this closes that gap. Applies uniformly to file/url/oci
// sources, verified or not, cached or freshly fetched.
func rejectEmbeddedBackingFile(path string) error {
	qemuImgPath, err := exec.LookPath("qemu-img")
	if err != nil {
		return fmt.Errorf("qemu-img not found in PATH: %w", err)
	}

	out, err := exec.Command(qemuImgPath, "info", "--output=json", path).Output()
	if err != nil {
		return fmt.Errorf("failed to inspect qemu base image '%s': %w", path, err)
	}

	var info qemuImgInfo
	if err := json.Unmarshal(out, &info); err != nil {
		return fmt.Errorf("failed to parse qemu-img info for '%s': %w", path, err)
	}

	if err := rejectExternalDataFile(path, info); err != nil {
		return err
	}

	if info.BackingFilename != "" {
		return fmt.Errorf("qemu base image '%s' is not a flattened image — it has its own backing file (%q) left over from however it was built, which won't exist on this machine. This isn't fixable locally: the image needs to be rebuilt with 'qemu-img convert' (flattening the backing chain into one self-contained file) and republished at its source. If this came from a local cache, delete it so a corrected image can be re-fetched: %s", path, info.BackingFilename, path)
	}

	return nil
}

// qemuImgInfo is the subset of `qemu-img info --output=json` (one element
// of the array with --backing-chain) that the base-image checks read.
type qemuImgInfo struct {
	Filename              string `json:"filename"`
	Format                string `json:"format"`
	BackingFilename       string `json:"backing-filename"`
	BackingFilenameFormat string `json:"backing-filename-format"`
	FormatSpecific        struct {
		Data struct {
			DataFile string `json:"data-file"`
		} `json:"data"`
	} `json:"format-specific"`
}

// rejectExternalDataFile refuses a qcow2 image that keeps its guest data in
// an external data file (the qcow2 "data-file" option) instead of inside
// itself. Like a backing file, that reference is just a path stored in the
// image header — an untrusted image could point it at any file on this
// machine and qemu would serve that file's bytes as the guest disk.
func rejectExternalDataFile(path string, info qemuImgInfo) error {
	if info.FormatSpecific.Data.DataFile != "" {
		return fmt.Errorf("qemu base image '%s' refers to an external data file (%q) — astrona only boots self-contained images, since that path could point anywhere on this machine. The image needs to be rebuilt without 'data_file' and republished at its source", path, info.FormatSpecific.Data.DataFile)
	}
	return nil
}

func acquireBaseImageUnchecked(img config.QEMUImageSource, baseDir, stateDir, hostArch string, out io.Writer, rep *ui.Reporter) (string, func(), error) {
	noopCleanup := func() {}

	ociArch := ociArchName(hostArch)
	source := strings.ReplaceAll(img.Source, "{ARCH}", ociArch)
	file := strings.ReplaceAll(img.File, "{ARCH}", ociArch)

	checksum, err := resolveChecksum(img, ociArch)
	if err != nil {
		return "", noopCleanup, err
	}

	verify := checksum != ""
	sourceType := strings.ToLower(img.Type)
	networkSourced := sourceType == "url" || sourceType == "oci"

	var algo, expectedHex string
	if verify {
		algo, expectedHex, err = parseChecksum(checksum)
		if err != nil {
			return "", noopCleanup, err
		}
	} else if networkSourced {
		rep.Warn("qemu image '%s' has no checksum set — booting it unverified. Set image.checksum or image.checksums to pin and verify it. Reusing/refreshing the local cache by best-effort online check instead (see `astrona images list`).", source)
	}

	if verify && networkSourced {
		if cachePath, ok, err := cacheHit(source, algo, expectedHex, rep); err != nil {
			return "", noopCleanup, err
		} else if ok {
			rep.Info("Using cached qemu base image (%s:%s)", algo, expectedHex[:12])
			return cachePath, noopCleanup, nil
		}
	}

	// unverifiedMeta, when non-nil, means "fetch (or re-fetch) and cache
	// under these paths" — a nil hitPath alongside it means there was
	// nothing usable cached yet; a non-empty hitPath alongside it means
	// there was a cached copy but the freshness check says it's stale.
	// unverifiedMeta nil with hitPath set means the cached copy is either
	// still fresh or unreachable-but-present — either way, boot it as-is.
	var unverifiedMeta *ImageCacheMeta
	var unverifiedDataPath, unverifiedMetaPath string
	if !verify && networkSourced {
		var hitPath string
		hitPath, unverifiedDataPath, unverifiedMetaPath, unverifiedMeta = unverifiedCacheHit(source, unverifiedCacheSource(img, source, ociArch), sourceType, ociArch, rep)
		if unverifiedMeta == nil {
			return hitPath, noopCleanup, nil
		}
	}

	var path string
	cleanup := noopCleanup

	switch sourceType {
	case "file":
		resolved, err := config.JoinWithinBaseDir(baseDir, source)
		if err != nil {
			return "", noopCleanup, fmt.Errorf("failed to resolve qemu base image path: %w", err)
		}
		path = resolved
		if _, err := os.Stat(path); os.IsNotExist(err) {
			return "", noopCleanup, fmt.Errorf("qemu base image does not exist: %s", path)
		}
	case "url":
		tmpPath, clean, err := config.DownloadToTemp(source, "astrona-qemu-image-*.img", maxQEMUImageDownloadBytes)
		if err != nil {
			return "", noopCleanup, fmt.Errorf("failed to download qemu base image from %s: %w", source, err)
		}
		path = tmpPath
		cleanup = clean
	case "oci":
		tmpPath, clean, err := pullOCIImage(source, ociArch, file, stateDir, out)
		if err != nil {
			return "", noopCleanup, err
		}
		path = tmpPath
		cleanup = clean
	default:
		return "", noopCleanup, fmt.Errorf("unsupported type '%s' for qemu image (must be 'file', 'url', or 'oci')", img.Type)
	}

	if verify {
		if err := verifyChecksum(path, expectedHex); err != nil {
			cleanup()
			return "", noopCleanup, err
		}
	}

	if verify && networkSourced {
		cachePath, err := cachedImagePath(source, algo, expectedHex)
		if err != nil {
			rep.Warn("could not resolve image cache dir, not caching this run: %s", err)
			return path, cleanup, nil
		}
		if err := persistToCache(path, cachePath); err != nil {
			rep.Warn("failed to cache downloaded qemu base image, will re-fetch next run: %s", err)
			return path, cleanup, nil
		}
		finalizeImageCacheMeta(cachePath, cachePath+".meta.json", &ImageCacheMeta{
			Source:   source,
			Type:     sourceType,
			Verified: true,
			SHA256:   expectedHex,
		}, rep)
		cleanup() // now duplicated in the cache — the fetched temp copy is redundant
		return cachePath, noopCleanup, nil
	}

	if !verify && networkSourced && unverifiedMeta != nil {
		if err := persistToCache(path, unverifiedDataPath); err != nil {
			rep.Warn("failed to cache qemu base image, will re-fetch/re-check next run: %s", err)
			return path, cleanup, nil
		}
		if sum, err := sha256File(unverifiedDataPath); err == nil {
			unverifiedMeta.SHA256 = sum
		}
		finalizeImageCacheMeta(unverifiedDataPath, unverifiedMetaPath, unverifiedMeta, rep)
		cleanup()
		return unverifiedDataPath, noopCleanup, nil
	}

	return path, cleanup, nil
}

// ImageCacheDir returns (creating if needed) ~/.astrona/cache/images —
// where checksum-verified qemu base images from "url"/"oci" sources are
// cached, keyed by their own checksum (see acquireBaseImage).
func ImageCacheDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to resolve user home dir: %w", err)
	}

	dir := filepath.Join(home, apphome.Name(), "cache", "images")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", fmt.Errorf("failed to create image cache dir '%s': %w", dir, err)
	}

	return dir, nil
}

// cacheSlug derives a filesystem-safe, human-readable prefix for a cached
// image's filename from its resolved source (the OCI ref or URL, with
// "{ARCH}" already substituted) — e.g.
// "ghcr.io/astrona-io/ubuntu-qcow2-image:24.04-base-arm64" becomes
// "ubuntu-qcow2-image-24.04-base-arm64", so `ls ~/.astrona/cache/images`
// shows what an image actually is instead of only a hash. Purely cosmetic:
// the hash suffix cachedImagePath appends is what actually identifies the
// entry — this never affects cache lookups' correctness, only readability.
func cacheSlug(resolvedSource string) string {
	slug := resolvedSource
	if i := strings.LastIndex(slug, "/"); i != -1 {
		slug = slug[i+1:]
	}

	var b strings.Builder
	for _, r := range slug {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}

	trimmed := strings.Trim(b.String(), "-")
	if trimmed == "" {
		return "image"
	}
	return trimmed
}

// cachedImagePath returns where a checksum-verified image would live in the
// cache: cacheSlug(resolvedSource), suffixed with a short hash so the entry
// is still uniquely keyed by content — two labs (or two revisions of one
// lab, or two differently-named sources that happen to resolve to the same
// bytes) never collide, even if their slug matches or their full digest
// does. The short hash is cosmetic-length only (12 hex chars, same as the
// "Using cached qemu base image" log line) — verifyChecksum always checks
// the full digest regardless of what's in the filename.
func cachedImagePath(resolvedSource, algo, hexDigest string) (string, error) {
	dir, err := ImageCacheDir()
	if err != nil {
		return "", err
	}

	shortHash := hexDigest
	if len(shortHash) > 12 {
		shortHash = shortHash[:12]
	}

	name := fmt.Sprintf("%s-%s-%s.qcow2", cacheSlug(resolvedSource), algo, shortHash)
	return filepath.Join(dir, name), nil
}

// cacheHit checks whether expectedHex is already in the image cache and, if
// so, re-verifies it before trusting it — a corrupted or tampered cache
// entry is never silently booted, it's just treated as a miss (removed, so
// a slow re-fetch on this run is enough to fix it rather than every run).
func cacheHit(resolvedSource, algo, expectedHex string, rep *ui.Reporter) (string, bool, error) {
	cachePath, err := cachedImagePath(resolvedSource, algo, expectedHex)
	if err != nil {
		return "", false, err
	}

	if _, err := os.Stat(cachePath); err != nil {
		return "", false, nil
	}

	if err := verifyChecksum(cachePath, expectedHex); err != nil {
		rep.Warn("cached qemu base image failed checksum verification, discarding and re-fetching: %s", err)
		os.Remove(cachePath)
		return "", false, nil
	}

	return cachePath, true, nil
}

// persistToCache copies a checksum-verified image into the cache at
// cachePath, writing to a same-directory temp file and renaming into place
// (rename is atomic within one directory) so a concurrent astrona
// invocation never observes a partially-written cache entry.
func persistToCache(srcPath, cachePath string) error {
	tmp, err := os.CreateTemp(filepath.Dir(cachePath), ".cache-*.tmp")
	if err != nil {
		return fmt.Errorf("failed to create cache temp file: %w", err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath) // no-op once successfully renamed into place

	src, err := os.Open(srcPath)
	if err != nil {
		tmp.Close()
		return fmt.Errorf("failed to open '%s' to cache it: %w", srcPath, err)
	}
	defer src.Close()

	if _, err := io.Copy(tmp, src); err != nil {
		tmp.Close()
		return fmt.Errorf("failed to copy '%s' into cache: %w", srcPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("failed to finalize cache file: %w", err)
	}

	if err := os.Rename(tmpPath, cachePath); err != nil {
		return fmt.Errorf("failed to move cache file into place: %w", err)
	}

	return nil
}

// ImageCacheMeta is the sidecar (<entry>.meta.json, next to <entry>.qcow2 in
// ImageCacheDir) astrona writes for every cache entry it creates — both the
// long-standing checksum-verified kind (Verified: true) and the
// source-keyed unverified kind this struct was added for (Verified: false).
// It exists purely for `astrona images list` and, for unverified entries,
// to remember what to compare a freshness check's result against next time
// (ETag/LastModified for "url", the manifest Digest for "oci"). It is never
// itself trusted for verification — verifyChecksum always re-reads the
// actual cached file for that; SHA256 here is informational only for the
// unverified path (still checksum-derived and enforced on the verified
// path, same as always).
type ImageCacheMeta struct {
	Source       string    `json:"source"`
	Type         string    `json:"type"`
	Verified     bool      `json:"verified"`
	ETag         string    `json:"etag,omitempty"`
	LastModified string    `json:"lastModified,omitempty"`
	Digest       string    `json:"digest,omitempty"`
	SHA256       string    `json:"sha256,omitempty"`
	SizeBytes    int64     `json:"sizeBytes,omitempty"`
	CachedAt     time.Time `json:"cachedAt"`
}

// LoadImageCacheMeta reads a cache entry's sidecar metadata file. A missing
// file is not an error (nil, nil) — a cache entry can predate this field, or
// its own metadata write can have failed on a previous run without that
// being fatal to the cache entry itself (see finalizeImageCacheMeta).
func LoadImageCacheMeta(metaPath string) (*ImageCacheMeta, error) {
	data, err := os.ReadFile(metaPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to read image cache metadata '%s': %w", metaPath, err)
	}

	var m ImageCacheMeta
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("failed to parse image cache metadata '%s': %w", metaPath, err)
	}
	return &m, nil
}

// saveImageCacheMeta writes meta to metaPath via the same write-to-temp-then-
// rename pattern persistToCache uses for the image data itself, so a
// concurrent astrona invocation never observes a half-written metadata file.
func saveImageCacheMeta(metaPath string, meta *ImageCacheMeta) error {
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to encode image cache metadata: %w", err)
	}

	tmp := metaPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return fmt.Errorf("failed to write image cache metadata: %w", err)
	}
	if err := os.Rename(tmp, metaPath); err != nil {
		return fmt.Errorf("failed to move image cache metadata into place: %w", err)
	}
	return nil
}

// finalizeImageCacheMeta fills in the fields only known once dataPath exists
// on disk (its size, and "now" as the cache time) and saves meta to
// metaPath. Best-effort by design, matching persistToCache's own
// error-handling: a metadata write failure only degrades `astrona images
// list`'s output for this entry, it never invalidates the cached image data
// itself, so it's logged and swallowed rather than propagated.
func finalizeImageCacheMeta(dataPath, metaPath string, meta *ImageCacheMeta, rep *ui.Reporter) {
	if info, err := os.Stat(dataPath); err == nil {
		meta.SizeBytes = info.Size()
	}
	meta.CachedAt = time.Now()

	if err := saveImageCacheMeta(metaPath, meta); err != nil {
		rep.Warn("failed to save image cache metadata: %s", err)
	}
}

// sha256File hashes path's contents, returning the lowercase hex digest.
// Used to record an unverified cache entry's own content hash for display
// (ImageCacheMeta.SHA256) — informational only, never re-checked the way a
// verified entry's checksum is by cacheHit.
func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("failed to open '%s' to hash it: %w", path, err)
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("failed to read '%s' to hash it: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// unverifiedCacheKey derives a short, stable, content-independent id from
// resolvedSource alone — there's no checksum to content-address this cache
// entry by (that's the whole reason it exists: acquireBaseImage's
// unverified path), so identity is the source string itself.
func unverifiedCacheKey(resolvedSource string) string {
	sum := sha256.Sum256([]byte(resolvedSource))
	return hex.EncodeToString(sum[:])[:12]
}

// unverifiedCachePaths returns where a source-keyed (checksum-less) cache
// entry for resolvedSource would live: its image data and its metadata
// sidecar. Suffixed "-unverified-" so these entries are visually distinct
// from checksum-keyed ones (cachedImagePath) when browsing the cache dir by
// hand, and so the two naming schemes can never collide.
func unverifiedCachePaths(resolvedSource string) (dataPath, metaPath string, err error) {
	dir, err := ImageCacheDir()
	if err != nil {
		return "", "", err
	}

	base := fmt.Sprintf("%s-unverified-%s", cacheSlug(resolvedSource), unverifiedCacheKey(resolvedSource))
	dataPath = filepath.Join(dir, base+".qcow2")
	metaPath = filepath.Join(dir, base+".meta.json")
	return dataPath, metaPath, nil
}

// freshnessCheckTimeout bounds how long acquireBaseImage waits on a
// best-effort online freshness check (an HTTPS HEAD for "url", `oras
// manifest fetch --descriptor` for "oci") before treating the host as
// offline and falling back to whatever's cached — short on purpose, since
// an unreachable host should fail fast into that fallback rather than make
// every `astrona run` hang for the full download timeout just to find out.
const freshnessCheckTimeout = 15 * time.Second

// checkURLFreshness performs a lightweight HTTPS HEAD request — never a GET
// — to compare against a cached entry's stored ETag/Last-Modified without
// downloading the (potentially multi-GB) body. fresh is only ever true when
// prior is non-nil and at least one of ETag/Last-Modified matches what the
// server reports now; a source with neither header (some plain static file
// servers) can never report fresh — every run treats it as changed and
// re-downloads, which is correct given astrona has no other signal to trust.
func checkURLFreshness(source string, prior *ImageCacheMeta) (fresh bool, etag, lastModified string, err error) {
	if !strings.HasPrefix(source, "https://") {
		return false, "", "", fmt.Errorf("refusing to check non-https URL '%s': only https:// sources are allowed", source)
	}

	ctx, cancel := context.WithTimeout(context.Background(), freshnessCheckTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodHead, source, nil)
	if err != nil {
		return false, "", "", fmt.Errorf("failed to build freshness check request for '%s': %w", source, err)
	}

	resp, err := config.HTTPSOnlyClient(freshnessCheckTimeout).Do(req)
	if err != nil {
		return false, "", "", fmt.Errorf("failed to reach '%s' to check for updates: %w", source, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false, "", "", fmt.Errorf("server returned status checking '%s': %s", source, resp.Status)
	}

	etag = resp.Header.Get("ETag")
	lastModified = resp.Header.Get("Last-Modified")

	if prior != nil {
		if etag != "" && prior.ETag != "" {
			fresh = etag == prior.ETag
		} else if lastModified != "" && prior.LastModified != "" {
			fresh = lastModified == prior.LastModified
		}
	}

	return fresh, etag, lastModified, nil
}

// orasDescriptor is the subset of `oras manifest fetch --descriptor`'s JSON
// output checkOCIFreshness and pullOCIImage need. That command fetches only
// the manifest's own descriptor (a few hundred bytes: digest, size,
// mediaType) rather than the manifest body or any blob/layer — the cheapest
// way to learn "has this ref moved" ORAS offers, deliberately not a full
// `oras pull`.
type orasDescriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
}

// isOCIIndex reports whether mediaType is a multi-platform image index (OCI
// image index or Docker manifest list) rather than a single manifest.
func isOCIIndex(mediaType string) bool {
	return mediaType == "application/vnd.oci.image.index.v1+json" ||
		mediaType == "application/vnd.docker.distribution.manifest.list.v2+json"
}

// unverifiedCacheSource is the key a checksum-less image is cached under. An
// "oci" source with no "{ARCH}" in it may be a multi-arch image index — one
// ref for several images — so its key carries the arch; every other source
// is already per-arch (or arch-independent) and keeps its plain key.
func unverifiedCacheSource(img config.QEMUImageSource, source, ociArch string) string {
	if strings.EqualFold(img.Type, "oci") && !strings.Contains(img.Source, "{ARCH}") {
		return source + "#" + ociPlatform(ociArch)
	}
	return source
}

// ociPlatform is the OCI platform ("linux/arm64") of a guest arch.
func ociPlatform(ociArch string) string {
	return "linux/" + ociArch
}

// fetchOCIDescriptor runs `oras manifest fetch --descriptor` for ref. With a
// platform set, oras resolves ref as an image index and returns the
// descriptor of that platform's manifest instead.
func fetchOCIDescriptor(ctx context.Context, orasPath, ref, platform string) (orasDescriptor, error) {
	args := []string{"manifest", "fetch", "--descriptor"}
	if platform != "" {
		args = append(args, "--platform", platform)
	}
	out, err := exec.CommandContext(ctx, orasPath, append(args, ref)...).Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(bytes.TrimSpace(exitErr.Stderr)) > 0 {
			return orasDescriptor{}, fmt.Errorf("%w: %s", err, bytes.TrimSpace(exitErr.Stderr))
		}
		return orasDescriptor{}, err
	}

	var desc orasDescriptor
	if err := json.Unmarshal(out, &desc); err != nil {
		return orasDescriptor{}, fmt.Errorf("failed to parse oras manifest descriptor for '%s': %w", ref, err)
	}
	if desc.Digest == "" {
		return orasDescriptor{}, fmt.Errorf("oras returned no digest for '%s'", ref)
	}
	return desc, nil
}

// resolveOCIManifest returns the descriptor of the manifest astrona boots
// from ref on ociArch, and the platform to hand oras for it. A single
// manifest (one image per arch, usually picked with "{ARCH}" in the tag)
// comes back as-is with no platform: oras can't match a platform against an
// artifact's empty config, so passing one would fail. A multi-arch image
// index resolves to its "linux/<arch>" manifest — pulling the index itself
// would download every arch's image — and that manifest's digest is the
// one to track, since the index's own digest moves whenever any arch is
// republished.
func resolveOCIManifest(ctx context.Context, orasPath, ref, ociArch string) (orasDescriptor, string, error) {
	desc, err := fetchOCIDescriptor(ctx, orasPath, ref, "")
	if err != nil {
		return orasDescriptor{}, "", fmt.Errorf("failed to resolve manifest digest for '%s': %w", ref, err)
	}
	if !isOCIIndex(desc.MediaType) {
		return desc, "", nil
	}

	platform := ociPlatform(ociArch)
	desc, err = fetchOCIDescriptor(ctx, orasPath, ref, platform)
	if err != nil {
		return orasDescriptor{}, "", fmt.Errorf("image index '%s' has no usable %s image: %w", ref, platform, err)
	}
	return desc, platform, nil
}

// checkOCIFreshness resolves the digest of the manifest ref boots on ociArch
// (see resolveOCIManifest) and compares it against prior's stored digest.
// fresh is only true when prior is non-nil and its digest matches.
func checkOCIFreshness(ref, ociArch string, prior *ImageCacheMeta) (fresh bool, digest string, err error) {
	orasPath, lookErr := exec.LookPath("oras")
	if lookErr != nil {
		return false, "", fmt.Errorf("oras not found in PATH (required to check qemu image type 'oci' for updates): %w", lookErr)
	}

	ctx, cancel := context.WithTimeout(context.Background(), freshnessCheckTimeout)
	defer cancel()

	desc, _, err := resolveOCIManifest(ctx, orasPath, ref, ociArch)
	if err != nil {
		return false, "", err
	}

	if prior != nil {
		fresh = desc.Digest == prior.Digest
	}

	return fresh, desc.Digest, nil
}

// unverifiedCacheHit is acquireBaseImage's decision point for a
// checksum-less "url"/"oci" image source: reuse the cache, or fetch (and
// cache) again. It never errors — a freshness check failure (offline,
// timeout, source briefly unreachable) is exactly the case this exists to
// tolerate, not a reason to abort `astrona run`.
//
// Returns either:
//   - a non-empty hitPath and a nil meta: boot hitPath as-is (fresh cache
//     hit, or a stale/unreachable check with a cached copy to fall back on).
//   - an empty hitPath and a non-nil meta: nothing usable is cached (or the
//     cache is confirmed stale); acquireBaseImage should fetch normally and
//     then persist the result at dataPath/metaPath using the returned meta
//     (pre-filled with whatever ETag/Last-Modified/Digest this check learned,
//     so that gets recorded even though this run still had to fetch).
func unverifiedCacheHit(source, cacheSource, sourceType, ociArch string, rep *ui.Reporter) (hitPath, dataPath, metaPath string, meta *ImageCacheMeta) {
	dataPath, metaPath, err := unverifiedCachePaths(cacheSource)
	if err != nil {
		rep.Warn("could not resolve image cache dir, not caching this run: %s", err)
		return "", "", "", nil
	}

	_, statErr := os.Stat(dataPath)
	haveCache := statErr == nil

	prior, loadErr := LoadImageCacheMeta(metaPath)
	if loadErr != nil {
		rep.Warn("could not read image cache metadata, treating as uncached: %s", loadErr)
		prior = nil
	}

	var fresh bool
	var etag, lastModified, digest string
	var checkErr error
	if sourceType == "url" {
		fresh, etag, lastModified, checkErr = checkURLFreshness(source, prior)
	} else {
		fresh, digest, checkErr = checkOCIFreshness(source, ociArch, prior)
	}

	next := &ImageCacheMeta{
		Source:       source,
		Type:         sourceType,
		ETag:         etag,
		LastModified: lastModified,
		Digest:       digest,
	}

	switch {
	case checkErr != nil && haveCache:
		rep.Warn("could not check '%s' for updates (%s) — using cached qemu base image: %s", source, checkErr, dataPath)
		return dataPath, "", "", nil
	case checkErr != nil:
		rep.Warn("could not check '%s' for updates (%s), no local cache — fetching now", source, checkErr)
		return "", dataPath, metaPath, next
	case fresh && haveCache:
		rep.Info("Using cached qemu base image (unverified, up to date as of last check): %s", dataPath)
		return dataPath, "", "", nil
	default:
		if haveCache {
			rep.Info("Newer qemu base image available at '%s' — downloading and refreshing the cache", source)
		}
		return "", dataPath, metaPath, next
	}
}

// pullOCIImage pulls a qcow2 base image published as an OCI artifact (e.g. a
// ghcr.io package) via the `oras` CLI — the same shell-out-to-a-trusted-
// external-binary posture already given to kind/docker/qemu-img, since oras
// (not our own HTTP client) performs and controls the actual download. Only
// called on an image-cache miss (see acquireBaseImage) — a lab whose
// checksum is already cached never reaches this function.
// wantFile (config.QEMUImageSource.File) picks which *.qcow2 to use when the
// artifact contains more than one — see findQcow2InPull. A multi-arch image
// index is pulled for ociArch only (see resolveOCIManifest).
func pullOCIImage(ref, ociArch, wantFile, stateDir string, out io.Writer) (string, func(), error) {
	noopCleanup := func() {}

	orasPath, err := exec.LookPath("oras")
	if err != nil {
		return "", noopCleanup, fmt.Errorf("oras not found in PATH (required to pull qemu image type 'oci'): %w", err)
	}

	pullDir := filepath.Join(stateDir, "oci-image")
	os.RemoveAll(pullDir)
	if err := os.MkdirAll(pullDir, 0700); err != nil {
		return "", noopCleanup, fmt.Errorf("failed to create OCI pull dir: %w", err)
	}
	cleanup := func() { os.RemoveAll(pullDir) }

	ctx, cancel := context.WithTimeout(context.Background(), freshnessCheckTimeout)
	_, platform, err := resolveOCIManifest(ctx, orasPath, ref, ociArch)
	cancel()
	if err != nil {
		cleanup()
		return "", noopCleanup, err
	}

	args := []string{"pull", ref, "-o", pullDir}
	if platform != "" {
		args = append(args, "--platform", platform)
	}
	cmd := exec.Command(orasPath, args...)
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		cleanup()
		return "", noopCleanup, fmt.Errorf("failed to pull qemu base image '%s' via oras: %w", ref, err)
	}

	qcowPath, err := findQcow2InPull(pullDir, wantFile)
	if err != nil {
		cleanup()
		return "", noopCleanup, err
	}

	flattenedPath, err := flattenIfDelta(qcowPath, pullDir, stateDir, out)
	if err != nil {
		cleanup()
		return "", noopCleanup, err
	}
	if flattenedPath != qcowPath {
		return flattenedPath, func() {
			os.Remove(flattenedPath)
			cleanup()
		}, nil
	}

	return qcowPath, cleanup, nil
}

// flattenIfDelta inspects a freshly pulled qcowPath for its own embedded
// backing file (see rejectEmbeddedBackingFile) and, if present and its
// sibling data is sitting right there in the same pulled OCI artifact
// directory, flattens the two into one self-contained image via `qemu-img
// convert` — rather than caching only the picked file and silently
// discarding the sibling it depends on when the pull dir is cleaned up
// (exactly what broke ghcr.io/astrona-io/ubuntu-qcow2-image:24.04-lfcs-arm64:
// it ships base.qcow2 + a lab-specific image.qcow2 delta backed by it, as a
// deliberate space-saving pattern — findQcow2InPull's naming convention
// picks image.qcow2 and, before this, the base.qcow2 it depends on never
// made it into the cache).
//
// Returns qcowPath unchanged if it isn't a delta, or if it is one but its
// backing sibling genuinely isn't present in the pulled artifact — the
// latter is a real, unresolvable problem (not this astrona-io image's
// pattern), left for rejectEmbeddedBackingFile (acquireBaseImage) to reject
// with an actionable error rather than silently guessing.
//
// The pulled image is unverified input, and `qemu-img convert` copies
// whatever its backing chain points at into the flattened guest disk — so
// before converting, every file in that chain must resolve (symlinks
// included) to somewhere inside pullDir, the directory oras pulled the
// artifact into, be qcow2 with its backing format declared as qcow2 (no
// format probing), and carry no external data file. Otherwise an image
// could declare e.g. ~/.ssh/id_ed25519 as its backing file and have it
// folded into a disk the guest can read.
func flattenIfDelta(qcowPath, pullDir, stateDir string, progressOut io.Writer) (string, error) {
	qemuImgPath, err := exec.LookPath("qemu-img")
	if err != nil {
		return "", fmt.Errorf("qemu-img not found in PATH: %w", err)
	}

	qcowPath, err = filepath.Abs(qcowPath)
	if err != nil {
		return "", fmt.Errorf("failed to resolve pulled qemu image path: %w", err)
	}

	infoJSON, err := exec.Command(qemuImgPath, "info", "-f", "qcow2", "--output=json", qcowPath).Output()
	if err != nil {
		return "", fmt.Errorf("failed to inspect pulled qemu image '%s': %w", qcowPath, err)
	}
	var info qemuImgInfo
	if err := json.Unmarshal(infoJSON, &info); err != nil {
		return "", fmt.Errorf("failed to parse qemu-img info for '%s': %w", qcowPath, err)
	}
	if err := rejectExternalDataFile(qcowPath, info); err != nil {
		return "", err
	}
	if info.BackingFilename == "" {
		return qcowPath, nil
	}

	// qcow2 backing-file references are resolved relative to the image's own
	// directory unless already absolute.
	backingPath := info.BackingFilename
	if !filepath.IsAbs(backingPath) {
		backingPath = filepath.Join(filepath.Dir(qcowPath), backingPath)
	}
	if _, err := os.Lstat(backingPath); err != nil {
		return qcowPath, nil
	}
	if _, err := resolveWithinDir(backingPath, pullDir); err != nil {
		return "", fmt.Errorf("pulled qemu image '%s' declares backing file %q, which is not part of the pulled artifact — refusing to flatten it into the VM disk: %w", qcowPath, info.BackingFilename, err)
	}

	chainJSON, err := exec.Command(qemuImgPath, "info", "-f", "qcow2", "--backing-chain", "--output=json", qcowPath).Output()
	if err != nil {
		return "", fmt.Errorf("failed to inspect backing chain of pulled qemu image '%s': %w", qcowPath, err)
	}
	var chain []qemuImgInfo
	if err := json.Unmarshal(chainJSON, &chain); err != nil {
		return "", fmt.Errorf("failed to parse qemu-img backing chain for '%s': %w", qcowPath, err)
	}
	if err := checkBackingChain(chain, pullDir); err != nil {
		return "", fmt.Errorf("refusing to flatten pulled qemu image '%s': %w", qcowPath, err)
	}

	flattenedFile, err := os.CreateTemp(stateDir, "astrona-flattened-*.qcow2")
	if err != nil {
		return "", fmt.Errorf("failed to create temp file for flattening pulled qemu image: %w", err)
	}
	flattenedPath := flattenedFile.Name()
	flattenedFile.Close()
	os.Remove(flattenedPath) // qemu-img convert refuses to overwrite an existing file

	cmd := exec.Command(qemuImgPath, "convert", "-f", "qcow2", "-O", "qcow2", qcowPath, flattenedPath)
	cmd.Stdout = progressOut
	cmd.Stderr = progressOut
	if err := cmd.Run(); err != nil {
		os.Remove(flattenedPath)
		return "", fmt.Errorf("failed to flatten pulled qemu image '%s' (backed by '%s'): %w", qcowPath, backingPath, err)
	}

	return flattenedPath, nil
}

// checkBackingChain validates the `qemu-img info --backing-chain` output of
// a pulled delta image before flattenIfDelta converts it: every image in
// the chain must be a qcow2 file inside pullDir (after resolving symlinks),
// every backing reference must declare its format as qcow2 (so qemu never
// probes it), and no image may use an external data file.
func checkBackingChain(chain []qemuImgInfo, pullDir string) error {
	if len(chain) == 0 {
		return fmt.Errorf("qemu-img reported an empty backing chain")
	}
	for _, entry := range chain {
		if !filepath.IsAbs(entry.Filename) {
			return fmt.Errorf("backing chain entry %q is not a plain file path", entry.Filename)
		}
		if _, err := resolveWithinDir(entry.Filename, pullDir); err != nil {
			return fmt.Errorf("backing chain entry is not part of the pulled artifact: %w", err)
		}
		if entry.Format != "qcow2" {
			return fmt.Errorf("backing chain entry '%s' is format %q, expected qcow2", entry.Filename, entry.Format)
		}
		if err := rejectExternalDataFile(entry.Filename, entry); err != nil {
			return err
		}
		if entry.BackingFilename != "" && entry.BackingFilenameFormat != "qcow2" {
			return fmt.Errorf("backing chain entry '%s' does not declare its backing file %q as qcow2 (declared format: %q)", entry.Filename, entry.BackingFilename, entry.BackingFilenameFormat)
		}
	}
	return nil
}

// resolveWithinDir resolves path's symlinks and returns the real path,
// failing if it doesn't exist or doesn't land strictly inside dir (also
// symlink-resolved; dir itself doesn't count).
func resolveWithinDir(path, dir string) (string, error) {
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", fmt.Errorf("failed to resolve directory '%s': %w", dir, err)
	}
	realPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("failed to resolve '%s': %w", path, err)
	}
	rel, err := filepath.Rel(realDir, realPath)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return "", fmt.Errorf("'%s' resolves to '%s', outside '%s'", path, realPath, realDir)
	}
	return realPath, nil
}

// defaultOCIImageFile is the base name findQcow2InPull falls back to when
// image.file isn't set and the artifact has more than one *.qcow2 — the
// naming convention this repo expects published qcow2-base-image packages
// to follow: ship the canonical default under this exact name, any other
// file in the same artifact is a variant the lab author must opt into by
// name via image.file. Not a heuristic (never "pick the biggest one" or
// similar) — either this exact name exists, or findQcow2InPull still
// refuses to guess and asks for image.file.
const defaultOCIImageFile = "image.qcow2"

// findQcow2InPull walks dir (oras preserves each layer's title annotation as
// a relative path, e.g. "build/foo.qcow2", so this cannot assume a flat
// directory) for *.qcow2 files.
//
//   - wantFile set: must match exactly one file's base name — ambiguous or
//     absent matches are an error, never a guess.
//   - wantFile empty, exactly one *.qcow2 in the artifact: use it.
//   - wantFile empty, more than one: use defaultOCIImageFile if present;
//     otherwise error out listing candidates and asking for image.file.
func findQcow2InPull(dir, wantFile string) (string, error) {
	var matches []string

	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if strings.HasSuffix(strings.ToLower(d.Name()), ".qcow2") {
			matches = append(matches, path)
		}
		return nil
	})
	if err != nil {
		return "", fmt.Errorf("failed to read pulled OCI artifact dir '%s': %w", dir, err)
	}

	if wantFile != "" {
		var want []string
		for _, m := range matches {
			if filepath.Base(m) == wantFile {
				want = append(want, m)
			}
		}
		switch len(want) {
		case 0:
			return "", fmt.Errorf("image.file '%s' not found in pulled OCI artifact (found: %v)", wantFile, relBaseNames(matches))
		case 1:
			return want[0], nil
		default:
			return "", fmt.Errorf("image.file '%s' matched multiple files in pulled OCI artifact: %v", wantFile, want)
		}
	}

	switch len(matches) {
	case 0:
		return "", fmt.Errorf("pulled OCI artifact contained no .qcow2 file")
	case 1:
		return matches[0], nil
	default:
		for _, m := range matches {
			if filepath.Base(m) == defaultOCIImageFile {
				return m, nil
			}
		}
		return "", fmt.Errorf("pulled OCI artifact contains multiple .qcow2 files (%v) and none is named '%s' — set image.file to pick one", relBaseNames(matches), defaultOCIImageFile)
	}
}

// relBaseNames renders matches as base names for an error message.
func relBaseNames(matches []string) []string {
	names := make([]string, len(matches))
	for i, m := range matches {
		names[i] = filepath.Base(m)
	}
	return names
}

// createOverlayDisk creates a qcow2 overlay backed by basePath, so the base
// image is never opened for write by the running VM. basePath must be
// absolute — qcow2 backing-file references are resolved relative to the
// overlay's own directory otherwise, which breaks once the overlay and base
// don't live side by side (they don't: the overlay lives in stateDir).
func createOverlayDisk(basePath, stateDir string, diskSizeGB int, out io.Writer, rep *ui.Reporter) (string, error) {
	qemuImgPath, err := exec.LookPath("qemu-img")
	if err != nil {
		return "", fmt.Errorf("qemu-img not found in PATH: %w", err)
	}

	overlayPath := filepath.Join(stateDir, "overlay.qcow2")
	os.Remove(overlayPath)

	cmd := exec.Command(qemuImgPath, "create", "-f", "qcow2", "-F", "qcow2", "-b", basePath, overlayPath)
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to create overlay disk: %w", err)
	}

	if diskSizeGB > 0 {
		baseSize, err := qemuImgVirtualSize(qemuImgPath, basePath)
		if err != nil {
			return "", err
		}

		requested := int64(diskSizeGB) * 1024 * 1024 * 1024
		if requested <= baseSize {
			rep.Info("diskSizeGB %dG <= base image's own %.1fG, skipping resize (overlay already at least that big)", diskSizeGB, float64(baseSize)/(1024*1024*1024))
		} else {
			resizeCmd := exec.Command(qemuImgPath, "resize", overlayPath, fmt.Sprintf("%dG", diskSizeGB))
			resizeCmd.Stdout = out
			resizeCmd.Stderr = out
			if err := resizeCmd.Run(); err != nil {
				return "", fmt.Errorf("failed to resize overlay disk to %dG: %w", diskSizeGB, err)
			}
		}
	}

	return overlayPath, nil
}

// createExtraDisk creates one blank (no backing file) disk for cfg.ExtraDisks[index]
// — validated and defaulted by the caller — sized disk.SizeGB, in stateDir.
// Unlike createOverlayDisk there's no base image to back or resize against:
// the disk starts empty every time, same disposable-per-run posture as the
// main overlay disk.
func createExtraDisk(stateDir string, index int, format string, sizeGB int, out io.Writer) (string, error) {
	qemuImgPath, err := exec.LookPath("qemu-img")
	if err != nil {
		return "", fmt.Errorf("qemu-img not found in PATH: %w", err)
	}

	path := filepath.Join(stateDir, fmt.Sprintf("extra-disk-%d.%s", index, format))
	os.Remove(path)

	cmd := exec.Command(qemuImgPath, "create", "-f", format, path, fmt.Sprintf("%dG", sizeGB))
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to create extra disk %d (%dG, %s): %w", index, sizeGB, format, err)
	}

	return path, nil
}

// resolveExtraDisks validates and creates every disk in cfg.ExtraDisks,
// returning the resolved specs buildQEMUArgs needs.
func resolveExtraDisks(stateDir string, disks []config.QEMUExtraDisk, out io.Writer) ([]qemuExtraDiskSpec, error) {
	specs := make([]qemuExtraDiskSpec, 0, len(disks))
	for i, d := range disks {
		if d.SizeGB <= 0 {
			return nil, fmt.Errorf("runtime.qemu extraDisks[%d]: sizeGB must be > 0 (got %d) — an extra disk has no base image to inherit a size from", i, d.SizeGB)
		}

		format := d.Format
		if format == "" {
			format = "qcow2"
		} else if format != "qcow2" && format != "raw" {
			return nil, fmt.Errorf("runtime.qemu extraDisks[%d]: format must be 'qcow2' or 'raw' (got %q)", i, d.Format)
		}

		path, err := createExtraDisk(stateDir, i, format, d.SizeGB, out)
		if err != nil {
			return nil, err
		}

		specs = append(specs, qemuExtraDiskSpec{Path: path, Format: format, Serial: d.Serial})
	}

	return specs, nil
}

// deriveNetworkPort deterministically derives the loopback TCP port a named
// virtual network segment rendezvouses on, scoped to labName so two
// different labs using the same segment name (e.g. both calling it
// "server-net") never collide, and stable across the separate CreateQEMUVM
// calls that boot each VM in a multi-VM lab (see createMultiQEMUEnvironment)
// so the segment's two VMs agree on where to meet without any coordination
// beyond listing the same name in their own config.
func deriveNetworkPort(labName, networkName string) int {
	sum := sha256.Sum256([]byte(labName + "/" + networkName))
	return 20000 + int(binary.BigEndian.Uint16(sum[0:2]))%20000
}

// deriveMAC derives a stable, locally-administered MAC address for one NIC,
// keyed by everything that should make it unique (lab, VM, and which NIC —
// "mgmt" for the implicit net0, or the segment name for an additional one).
// Deterministic so re-running the same lab produces the same addresses,
// which is what lets buildCloudInitSeed's network-config match interfaces by
// MAC reliably across boots. 52:54:00 is QEMU/KVM's own registered OUI
// prefix, so a generated MAC still reads as "some qemu VM's NIC" the way
// qemu's own auto-assigned ones do.
func deriveMAC(labName, clusterName, nicKey string) string {
	sum := sha256.Sum256([]byte(labName + "/" + clusterName + "/" + nicKey))
	return fmt.Sprintf("52:54:00:%02x:%02x:%02x", sum[0], sum[1], sum[2])
}

// cidrsOverlap reports whether a and b share any address. Correct for any
// two CIDR blocks (not just equal-sized ones): CIDR ranges are always
// hierarchically aligned, so two of them overlap iff at least one's network
// address falls inside the other.
func cidrsOverlap(a, b *net.IPNet) bool {
	return a.Contains(b.IP) || b.Contains(a.IP)
}

// ResolveNetworkTopology validates a lab's runtime.networks declarations and
// every VM's own networks: references against them, then assigns each
// segment's two VMs a loopback TCP listen/connect role and a shared
// rendezvous port. Returns each VM's resolved NIC specs (buildQEMUArgs/
// buildCloudInitSeed's input), keyed by VM name — "" for a single-VM lab,
// matching config.QEMUVM.Name there.
//
// astrona's qemu networking backend is a plain loopback TCP socket per
// segment (qemu "-netdev socket,listen=.../connect=..."), not a shared
// multi-party one (multicast was tried and dropped: it doesn't reliably
// deliver on loopback on every host/OS this tool targets) — so a segment
// must be joined by exactly two VMs. The VM that declares a segment first
// (in the lab's own runtime.qemu order) always becomes the listener; since
// CreateEnvironment/createMultiQEMUEnvironment launch VMs strictly in that
// same order, one at a time, waiting for each to become SSH-ready before
// starting the next, the listener's socket is already open — set up at qemu
// process launch, long before its own guest OS finishes booting — by the
// time any later VM's connector tries to reach it.
func ResolveNetworkTopology(labName string, defs []config.QEMUNetworkDef, vms []config.QEMUVM, rep *ui.Reporter) (map[string][]QEMUNetworkSpec, error) {
	declared := make(map[string]*net.IPNet, len(defs))
	declaredOrder := make([]string, 0, len(defs))

	for i, d := range defs {
		name := strings.TrimSpace(d.Name)
		if name == "" {
			return nil, fmt.Errorf("runtime.networks[%d]: name is required", i)
		}
		if _, exists := declared[name]; exists {
			return nil, fmt.Errorf("runtime.networks[%d]: duplicate network name '%s'", i, name)
		}
		_, ipNet, err := net.ParseCIDR(d.CIDR)
		if err != nil {
			return nil, fmt.Errorf("runtime.networks[%d] ('%s'): cidr '%s' is not a valid CIDR range (e.g. \"10.10.1.0/24\"): %w", i, name, d.CIDR, err)
		}
		for _, other := range declaredOrder {
			if cidrsOverlap(ipNet, declared[other]) {
				return nil, fmt.Errorf("runtime.networks: '%s' (%s) overlaps '%s' (%s)", name, ipNet, other, declared[other])
			}
		}
		declared[name] = ipNet
		declaredOrder = append(declaredOrder, name)
	}

	if len(declaredOrder) > 0 {
		summary := make([]string, len(declaredOrder))
		for i, name := range declaredOrder {
			summary[i] = fmt.Sprintf("%s=%s", name, declared[name])
		}
		rep.Info("Networks: %s", strings.Join(summary, ", "))
	}

	segOrder := make([]string, 0)
	segMembers := make(map[string][]string) // segment name -> VM names, first-seen order

	for _, vm := range vms {
		seen := make(map[string]bool, len(vm.Networks))
		for i, n := range vm.Networks {
			name := strings.TrimSpace(n.Name)
			if name == "" {
				return nil, fmt.Errorf("runtime.qemu vm '%s' networks[%d]: name is required", vm.Name, i)
			}
			if seen[name] {
				return nil, fmt.Errorf("runtime.qemu vm '%s' networks[%d]: duplicate network name '%s' on this VM", vm.Name, i, name)
			}
			seen[name] = true

			ipNet, ok := declared[name]
			if !ok {
				return nil, fmt.Errorf("runtime.qemu vm '%s' networks[%d]: network '%s' is not declared in runtime.networks (declared: %v) — add it there first, with the CIDR range this VM's ipv4: should fall inside", vm.Name, i, name, declaredOrder)
			}

			ipv4 := strings.TrimSpace(n.IPv4)
			if ipv4 == "" {
				return nil, fmt.Errorf("runtime.qemu vm '%s' networks[%d] ('%s'): ipv4 is required — this segment has no DHCP server", vm.Name, i, name)
			}
			vmIP := net.ParseIP(ipv4)
			if vmIP == nil || vmIP.To4() == nil {
				return nil, fmt.Errorf("runtime.qemu vm '%s' networks[%d] ('%s'): ipv4 '%s' must be a plain IPv4 address (e.g. \"10.10.1.2\") — no /prefix, that's inherited from runtime.networks['%s']'s declared cidr", vm.Name, i, name, n.IPv4, name)
			}
			if !ipNet.Contains(vmIP) {
				return nil, fmt.Errorf("runtime.qemu vm '%s' networks[%d] ('%s'): ipv4 '%s' is not inside runtime.networks['%s']'s declared range %s", vm.Name, i, name, ipv4, name, ipNet)
			}

			if _, ok := segMembers[name]; !ok {
				segOrder = append(segOrder, name)
			}
			segMembers[name] = append(segMembers[name], vm.Name)
		}
	}

	segPort := make(map[string]int, len(segOrder))
	segListener := make(map[string]string, len(segOrder))
	for _, name := range segOrder {
		members := segMembers[name]
		if len(members) != 2 {
			return nil, fmt.Errorf("runtime.networks '%s' is joined by %d VM(s) (%v) — astrona's qemu networking backend supports exactly 2 VMs per segment (point-to-point)", name, len(members), members)
		}
		segPort[name] = deriveNetworkPort(labName, name)
		segListener[name] = members[0]
	}

	result := make(map[string][]QEMUNetworkSpec, len(vms))
	for _, vm := range vms {
		for _, n := range vm.Networks {
			name := strings.TrimSpace(n.Name)
			role := "connect"
			if segListener[name] == vm.Name {
				role = "listen"
			}
			// The declared segment's prefix length, not anything authored on
			// this VM, is what turns its bare ipv4: back into the CIDR form
			// cloud-init's network-config (and config.QEMUHandle.Networks, for
			// `astrona list`) actually need.
			ones, _ := declared[name].Mask.Size()
			result[vm.Name] = append(result[vm.Name], QEMUNetworkSpec{
				Name: name,
				IP:   fmt.Sprintf("%s/%d", strings.TrimSpace(n.IPv4), ones),
				Port: segPort[name],
				Role: role,
				MAC:  deriveMAC(labName, vm.Name, name),
			})
		}
	}

	return result, nil
}

// qemuImgVirtualSize returns basePath's virtual disk size in bytes (qcow2's
// declared capacity, not the sparse file size on disk) via `qemu-img info
// --output=json`, so createOverlayDisk can tell a genuine grow request
// (diskSizeGB > base) from a no-op/shrink one (base already that size or
// bigger) before ever calling `qemu-img resize` — resize refuses to shrink
// without --shrink, which would otherwise surface as an opaque exit-status-1.
func qemuImgVirtualSize(qemuImgPath, basePath string) (int64, error) {
	out, err := exec.Command(qemuImgPath, "info", "--output=json", basePath).Output()
	if err != nil {
		return 0, fmt.Errorf("failed to inspect base image '%s': %w", basePath, err)
	}

	var info struct {
		VirtualSize int64 `json:"virtual-size"`
	}
	if err := json.Unmarshal(out, &info); err != nil {
		return 0, fmt.Errorf("failed to parse qemu-img info for '%s': %w", basePath, err)
	}

	return info.VirtualSize, nil
}

// runSSHKeygen invokes `ssh-keygen -t ed25519 -N ""` writing the keypair to
// privKeyPath(+".pub"), removing anything already there first. The shared
// low-level step behind both generateEphemeralSSHKey (a VM's own host-access
// key, persisted for the VM's lifetime) and generateInMemorySSHKeyPair (a
// lab's inter-VM sshAccess trust, never persisted) — the two differ only in
// where privKeyPath lives and what happens to it afterward.
func runSSHKeygen(privKeyPath, comment string, out io.Writer) (pubKey string, err error) {
	os.Remove(privKeyPath)
	os.Remove(privKeyPath + ".pub")

	keygenPath, err := exec.LookPath("ssh-keygen")
	if err != nil {
		return "", fmt.Errorf("ssh-keygen not found in PATH: %w", err)
	}

	cmd := exec.Command(keygenPath, "-t", "ed25519", "-N", "", "-f", privKeyPath, "-C", comment)
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to generate SSH key ('%s'): %w", comment, err)
	}

	pubBytes, err := os.ReadFile(privKeyPath + ".pub")
	if err != nil {
		return "", fmt.Errorf("failed to read generated SSH public key: %w", err)
	}

	return strings.TrimSpace(string(pubBytes)), nil
}

// generateEphemeralSSHKey creates a fresh ed25519 keypair in stateDir, named
// filename(+".pub"). Never reused across labs or runs — DestroyQEMUVM
// removes the whole state dir, so the key never outlives its VM.
func generateEphemeralSSHKey(stateDir, filename string, out io.Writer) (privKeyPath, pubKey string, err error) {
	privKeyPath = filepath.Join(stateDir, filename)

	pubKey, err = runSSHKeygen(privKeyPath, "astrona-lab", out)
	if err != nil {
		return "", "", err
	}

	if err := os.Chmod(privKeyPath, 0600); err != nil {
		return "", "", fmt.Errorf("failed to set permissions on SSH private key: %w", err)
	}

	return privKeyPath, pubKey, nil
}

// generateInMemorySSHKeyPair generates an ed25519 keypair into a throwaway
// temp dir and returns both halves as strings, removing the temp dir before
// returning — used for a lab's inter-VM sshAccess trust, where neither half
// needs to persist on the host: the private half is embedded straight into
// its source VM's cloud-init seed, the public half into every target's (see
// ResolveInterVMTrust).
func generateInMemorySSHKeyPair() (privateKey, publicKey string, err error) {
	tmpDir, err := os.MkdirTemp("", "astrona-ssh-key-*")
	if err != nil {
		return "", "", fmt.Errorf("failed to create temp dir for SSH key generation: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	privPath := filepath.Join(tmpDir, "id_ed25519")
	pubKey, err := runSSHKeygen(privPath, "astrona-lab-internal", io.Discard)
	if err != nil {
		return "", "", err
	}

	privBytes, err := os.ReadFile(privPath)
	if err != nil {
		return "", "", fmt.Errorf("failed to read generated inter-VM SSH private key: %w", err)
	}

	return string(privBytes), pubKey, nil
}

// InterVMTrust is what buildCloudInitSeed needs, for one VM, to wire up the
// sshAccess edges (config.QEMUVM.SSHAccess) that VM participates in — as a
// source (privateKey + a ~/.ssh/config Host entry per accessTargets entry)
// and/or as a target (extraAuthorizedKeys: one public key per other VM
// granted access to it). Always non-nil for a VM that ResolveInterVMTrust
// ran over, even when both are empty (a VM with no sshAccess edges at all in
// either direction) — buildCloudInitSeed treats that as a no-op, not a
// special case.
type InterVMTrust struct {
	privateKey          string            // this VM's own generated private key, PEM — "" if it grants itself no sshAccess
	accessTargets       map[string]string // target VM name -> its bare IP on the segment shared with this VM (only when privateKey != "")
	extraAuthorizedKeys []string          // public keys of every other VM this VM has granted sshAccess to
}

// ResolveInterVMTrust computes every VM's InterVMTrust for a lab, from the
// lab's own runtime.qemu list — called once, for the whole lab, before any
// VM boots (same reason ResolveNetworkTopology is): a target's
// authorized_keys must already include its source's public key by the time
// cloud-init runs on that target's first boot, regardless of which VM in
// vms actually boots first.
//
// A sshAccess edge requires its two VMs share a runtime.networks segment
// (checked directly against each VM's own Networks list — astrona's
// point-to-point qemu networking backend means at most one shared segment
// is possible per pair, see ResolveNetworkTopology) since sshAccess wires up
// trust over a path that has to already exist, not connectivity of its own.
func ResolveInterVMTrust(vms []config.QEMUVM) (map[string]*InterVMTrust, error) {
	byName := make(map[string]config.QEMUVM, len(vms))
	trust := make(map[string]*InterVMTrust, len(vms))
	for _, vm := range vms {
		byName[vm.Name] = vm
		trust[vm.Name] = &InterVMTrust{}
	}

	for _, vm := range vms {
		if len(vm.SSHAccess) == 0 {
			continue
		}

		privKey, pubKey, err := generateInMemorySSHKeyPair()
		if err != nil {
			return nil, fmt.Errorf("runtime.qemu vm '%s': failed to generate sshAccess key: %w", vm.Name, err)
		}

		t := trust[vm.Name]
		t.privateKey = privKey
		t.accessTargets = make(map[string]string, len(vm.SSHAccess))

		for _, targetName := range vm.SSHAccess {
			if targetName == vm.Name {
				return nil, fmt.Errorf("runtime.qemu vm '%s': sshAccess cannot reference itself", vm.Name)
			}
			target, ok := byName[targetName]
			if !ok {
				return nil, fmt.Errorf("runtime.qemu vm '%s': sshAccess references unknown vm '%s'", vm.Name, targetName)
			}

			ip, err := sharedSegmentIP(vm, target)
			if err != nil {
				return nil, fmt.Errorf("runtime.qemu vm '%s': sshAccess to '%s': %w", vm.Name, targetName, err)
			}
			t.accessTargets[targetName] = ip

			trust[targetName].extraAuthorizedKeys = append(trust[targetName].extraAuthorizedKeys, pubKey)
		}
	}

	return trust, nil
}

// sharedSegmentIP finds the one runtime.networks segment both source and
// target join and returns target's bare ipv4 address on it — the address
// source's guest OS can actually reach target at. Errors when they share no
// segment at all: sshAccess can only ever grant trust over connectivity
// that already exists, not create it.
func sharedSegmentIP(source, target config.QEMUVM) (string, error) {
	targetIPs := make(map[string]string, len(target.Networks))
	for _, n := range target.Networks {
		targetIPs[strings.TrimSpace(n.Name)] = strings.TrimSpace(n.IPv4)
	}
	for _, n := range source.Networks {
		if ip, ok := targetIPs[strings.TrimSpace(n.Name)]; ok {
			return ip, nil
		}
	}
	return "", fmt.Errorf("vm '%s' and vm '%s' don't share a runtime.networks segment — sshAccess needs both VMs on the same one", source.Name, target.Name)
}

// interVMRuncmd renders the cloud-config `runcmd:` block that installs
// trust's inter-VM access identity (private key + one ~/.ssh/config Host
// alias per accessTargets entry) — only called when trust.privateKey != "".
//
// Deliberately a runcmd, not write_files: cloud-init's default module order
// runs write_files before users-groups/ssh, i.e. before qemuSSHUser (and its
// $HOME) exist yet — files staged there earlier would land with the wrong
// owner, or under a directory NoCloud's module skips because it thinks it's
// already there. runcmd is one of the very last modules, well after the user
// and its ~/.ssh (owned, mode 700, built by cloud-init's own ssh module)
// already exist. Key/config content travels as base64 inside the runcmd
// string, sidestepping any YAML quoting/escaping pitfall a raw heredoc would
// have to worry about.
func interVMRuncmd(trust *InterVMTrust) string {
	targetNames := make([]string, 0, len(trust.accessTargets))
	for name := range trust.accessTargets {
		targetNames = append(targetNames, name)
	}
	sort.Strings(targetNames)

	var sshConfig strings.Builder
	for _, name := range targetNames {
		fmt.Fprintf(&sshConfig, "Host %s\n  HostName %s\n  User %s\n  IdentityFile /home/%s/.ssh/id_ed25519_internal\n  StrictHostKeyChecking accept-new\n\n",
			name, trust.accessTargets[name], qemuSSHUser, qemuSSHUser)
	}

	var b strings.Builder
	b.WriteString("runcmd:\n")
	fmt.Fprintf(&b, "  - install -d -m 700 -o %s -g %s /home/%s/.ssh\n", qemuSSHUser, qemuSSHUser, qemuSSHUser)
	fmt.Fprintf(&b, "  - \"echo %s | base64 -d > /home/%s/.ssh/id_ed25519_internal\"\n", base64.StdEncoding.EncodeToString([]byte(trust.privateKey)), qemuSSHUser)
	fmt.Fprintf(&b, "  - chmod 600 /home/%s/.ssh/id_ed25519_internal\n", qemuSSHUser)
	fmt.Fprintf(&b, "  - chown %s:%s /home/%s/.ssh/id_ed25519_internal\n", qemuSSHUser, qemuSSHUser, qemuSSHUser)
	fmt.Fprintf(&b, "  - \"echo %s | base64 -d > /home/%s/.ssh/config\"\n", base64.StdEncoding.EncodeToString([]byte(sshConfig.String())), qemuSSHUser)
	fmt.Fprintf(&b, "  - chmod 600 /home/%s/.ssh/config\n", qemuSSHUser)
	fmt.Fprintf(&b, "  - chown %s:%s /home/%s/.ssh/config\n", qemuSSHUser, qemuSSHUser, qemuSSHUser)

	return b.String()
}

// cloudInitHostname derives a valid cloud-init hostname/instance-id from a
// lab's clusterName (e.g. "qemu-basics-01") instead of a generic hardcoded
// stand-in, so a VM's identity inside the guest matches the lab that booted
// it. Lowercases and replaces anything outside [a-z0-9-] with '-' (dots too,
// so the result is one RFC 1123 label). A name longer than 63 chars (the
// DNS label limit cloud-init's hostname module ultimately writes to
// /etc/hostname) keeps a prefix plus a short hash of the full name, so two
// long names that share a prefix (the VMs of one multi-VM lab) stay distinct
// and the same name always maps to the same hostname. The result never ends
// in a hyphen.
func cloudInitHostname(clusterName string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(clusterName) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}

	name := strings.Trim(b.String(), "-")
	if name == "" {
		return "astrona-lab"
	}
	if len(name) > maxHostnameLen {
		sum := sha256.Sum256([]byte(name))
		suffix := hex.EncodeToString(sum[:])[:hostnameHashLen]
		prefix := strings.TrimRight(name[:maxHostnameLen-hostnameHashLen-1], "-")
		name = prefix + "-" + suffix
	}

	return name
}

// maxHostnameLen is the longest hostname cloudInitHostname returns: one DNS
// label (RFC 1123).
const maxHostnameLen = 63

// hostnameHashLen is how many hex chars of the full name's hash a shortened
// hostname ends with.
const hostnameHashLen = 8

// buildCloudInitSeed writes a NoCloud user-data/meta-data pair — creating an
// SSH user with pubKey as its credential (and optionally password auth
// enabled) — plus, when this VM has any extra NICs, a network-config file
// giving each one (mgmt included) a fixed address via MAC match: mgmt stays
// on the existing DHCP-via-SLIRP behavior, every entry in networks gets its
// authored static IP, since the multicast segments they ride have no DHCP
// server of their own. All written into a dedicated subdirectory (never the
// whole stateDir, which also holds the private key and disk images) and
// packed into a "cidata"-labeled ISO9660 image via whichever ISO tool is
// available.
//
// trust layers this VM's inter-VM sshAccess wiring (ResolveInterVMTrust) on
// top: extra ssh_authorized_keys entries for every other VM granted access
// to this one, and — only when this VM is itself a sshAccess source — an
// appended runcmd block installing its access identity (interVMRuncmd). Pass
// nil for a VM with no sshAccess edges in either direction (e.g. every VM in
// a single-VM lab).
func buildCloudInitSeed(stateDir, clusterName, pubKey, adminPubKey string, passwordAuth bool, mgmtMAC string, networks []QEMUNetworkSpec, trust *InterVMTrust, out io.Writer) (string, error) {
	seedSrcDir := filepath.Join(stateDir, "cidata-src")
	if err := os.MkdirAll(seedSrcDir, 0700); err != nil {
		return "", fmt.Errorf("failed to create cloud-init seed source dir: %w", err)
	}

	hostname := cloudInitHostname(clusterName)

	sshPwAuth := "false"
	lockPasswd := "true"
	if passwordAuth {
		sshPwAuth = "true"
		lockPasswd = "false"
	}

	authorizedKeys := []string{pubKey}
	if trust != nil {
		authorizedKeys = append(authorizedKeys, trust.extraAuthorizedKeys...)
	}

	var userDataBuf strings.Builder
	fmt.Fprintf(&userDataBuf, `#cloud-config
hostname: %s
users:
  - name: %s
    sudo: ALL=(ALL) NOPASSWD:ALL
    shell: /bin/bash
    lock_passwd: %s
    ssh_authorized_keys:
`, hostname, qemuSSHUser, lockPasswd)
	for _, k := range authorizedKeys {
		fmt.Fprintf(&userDataBuf, "      - %s\n", k)
	}
	// Dedicated superuser the CLI's own scripts run as (see adminSSHUser).
	// Always locked to key auth only, independent of passwordAuth/lockPasswd
	// above, which only govern the human-facing qemuSSHUser account.
	fmt.Fprintf(&userDataBuf, `  - name: %s
    sudo: ALL=(ALL) NOPASSWD:ALL
    shell: /bin/bash
    lock_passwd: true
    ssh_authorized_keys:
      - %s
`, adminSSHUser, adminPubKey)
	fmt.Fprintf(&userDataBuf, "ssh_pwauth: %s\ndisable_root: true\n", sshPwAuth)

	if trust != nil && trust.privateKey != "" {
		userDataBuf.WriteString(interVMRuncmd(trust))
	}

	userData := userDataBuf.String()
	metaData := fmt.Sprintf("instance-id: %s\nlocal-hostname: %s\n", hostname, hostname)

	userDataPath := filepath.Join(seedSrcDir, "user-data")
	metaDataPath := filepath.Join(seedSrcDir, "meta-data")

	if err := os.WriteFile(userDataPath, []byte(userData), 0600); err != nil {
		return "", fmt.Errorf("failed to write cloud-init user-data: %w", err)
	}
	if err := os.WriteFile(metaDataPath, []byte(metaData), 0600); err != nil {
		return "", fmt.Errorf("failed to write cloud-init meta-data: %w", err)
	}

	files := []string{userDataPath, metaDataPath}

	// Only written when there's at least one extra NIC — with none, leaving
	// network-config out entirely preserves cloud-init's existing default
	// (DHCP on every interface, unchanged from before Networks existed).
	if len(networks) > 0 {
		var netCfg strings.Builder
		netCfg.WriteString("version: 2\nethernets:\n")
		fmt.Fprintf(&netCfg, "  mgmt:\n    match:\n      macaddress: \"%s\"\n    dhcp4: true\n", mgmtMAC)
		for i, n := range networks {
			fmt.Fprintf(&netCfg, "  net%d:\n    match:\n      macaddress: \"%s\"\n    addresses: [\"%s\"]\n", i+1, n.MAC, n.IP)
		}

		networkConfigPath := filepath.Join(seedSrcDir, "network-config")
		if err := os.WriteFile(networkConfigPath, []byte(netCfg.String()), 0600); err != nil {
			return "", fmt.Errorf("failed to write cloud-init network-config: %w", err)
		}
		files = append(files, networkConfigPath)
	}

	isoPath := filepath.Join(stateDir, "seed.iso")
	os.Remove(isoPath)

	tool, args, err := isoBuildCommand(seedSrcDir, files, isoPath)
	if err != nil {
		return "", err
	}

	cmd := exec.Command(tool, args...)
	cmd.Stdout = out
	cmd.Stderr = out
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("failed to build cloud-init seed image: %w", err)
	}

	return isoPath, nil
}

// isoBuildCommand picks the first available ISO9660 tool. hdiutil (macOS
// builtin) takes a source directory rather than an explicit file list, which
// is exactly why buildCloudInitSeed uses a dedicated seedSrcDir containing
// only user-data/meta-data(/network-config) — pointing hdiutil at the whole
// stateDir would bundle the SSH private key and disk images into the seed
// ISO. files is user-data and meta-data, plus network-config when this VM
// has any extra NICs (buildCloudInitSeed decides that, not this function).
func isoBuildCommand(seedSrcDir string, files []string, isoPath string) (string, []string, error) {
	if path, err := exec.LookPath("mkisofs"); err == nil {
		return path, append([]string{"-output", isoPath, "-volid", "CIDATA", "-joliet", "-rock"}, files...), nil
	}
	if path, err := exec.LookPath("genisoimage"); err == nil {
		return path, append([]string{"-output", isoPath, "-volid", "CIDATA", "-joliet", "-rock"}, files...), nil
	}
	if path, err := exec.LookPath("xorriso"); err == nil {
		return path, append([]string{"-as", "genisoimage", "-output", isoPath, "-volid", "CIDATA", "-joliet", "-rock"}, files...), nil
	}
	if path, err := exec.LookPath("hdiutil"); err == nil {
		return path, []string{"makehybrid", "-o", isoPath, "-iso", "-joliet", "-default-volume-name", "CIDATA", seedSrcDir}, nil
	}
	return "", nil, fmt.Errorf("no ISO build tool found in PATH (need one of: mkisofs, genisoimage, xorriso, hdiutil)")
}

// aarch64FirmwareCandidates are the well-known install locations for the
// edk2/AAVMF aarch64 UEFI "CODE" firmware image across package managers and
// OSes. -machine virt (used for aarch64 guests) has no legacy BIOS, so
// booting it requires this firmware regardless of guest OS.
var aarch64FirmwareCandidates = []string{
	"/opt/homebrew/share/qemu/edk2-aarch64-code.fd", // macOS, Homebrew on Apple Silicon
	"/usr/local/share/qemu/edk2-aarch64-code.fd",    // macOS, Homebrew on Intel
	"/usr/share/AAVMF/AAVMF_CODE.fd",                // Debian/Ubuntu (qemu-efi-aarch64)
	"/usr/share/qemu-efi-aarch64/QEMU_EFI.fd",       // older Debian/Ubuntu naming
	"/usr/share/edk2/aarch64/QEMU_EFI.fd",           // Fedora/RHEL (edk2-aarch64)
	"/usr/share/edk2-armvirt/aarch64/QEMU_EFI.fd",   // openSUSE
}

// locateAArch64Firmware finds the edk2/AAVMF aarch64 UEFI CODE image needed
// to boot -machine virt. Checked, in order: an explicit override
// (ASTRONA_QEMU_AARCH64_FIRMWARE), `brew --prefix qemu`'s share dir (covers
// non-default Homebrew prefixes), then a fixed list of common OS/package
// install paths.
func locateAArch64Firmware() (string, error) {
	if override := os.Getenv("ASTRONA_QEMU_AARCH64_FIRMWARE"); override != "" {
		if _, err := os.Stat(override); err != nil {
			return "", fmt.Errorf("ASTRONA_QEMU_AARCH64_FIRMWARE is set to '%s' but it does not exist: %w", override, err)
		}
		return override, nil
	}

	if brewPrefix, err := exec.Command("brew", "--prefix", "qemu").Output(); err == nil {
		candidate := filepath.Join(strings.TrimSpace(string(brewPrefix)), "share", "qemu", "edk2-aarch64-code.fd")
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}

	for _, candidate := range aarch64FirmwareCandidates {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}

	return "", fmt.Errorf("no aarch64 UEFI firmware found (tried %d common install paths) — install one (e.g. 'brew install qemu' on macOS, 'apt install qemu-efi-aarch64' on Debian/Ubuntu) or set ASTRONA_QEMU_AARCH64_FIRMWARE to its path", len(aarch64FirmwareCandidates))
}

// createUEFIVars makes a fresh, per-VM, writable UEFI variable store sized
// to match the read-only CODE firmware (pflash requires both halves to be
// the same size). Recreated on every CreateQEMUVM call, matching the
// disposable-overlay-disk pattern — VM state doesn't persist across `lab
// up` runs.
func createUEFIVars(codePath, stateDir string) (string, error) {
	info, err := os.Stat(codePath)
	if err != nil {
		return "", fmt.Errorf("failed to stat aarch64 firmware '%s': %w", codePath, err)
	}

	varsPath := filepath.Join(stateDir, "efi-vars.fd")
	f, err := os.OpenFile(varsPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return "", fmt.Errorf("failed to create UEFI vars file: %w", err)
	}
	defer f.Close()

	if err := f.Truncate(info.Size()); err != nil {
		return "", fmt.Errorf("failed to size UEFI vars file: %w", err)
	}

	return varsPath, nil
}

// pickFreePort asks the OS for an unused TCP port on localhost.
func pickFreePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, fmt.Errorf("failed to pick a free port: %w", err)
	}
	defer l.Close()

	return l.Addr().(*net.TCPAddr).Port, nil
}

// readPidfile polls for qemu's -pidfile to appear: with -daemonize, qemu
// forks into the background and writes the pidfile itself after
// backgrounding, so there's a short window after cmd.Run() returns before
// the file exists.
func readPidfile(path string, timeout time.Duration) (int, error) {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			if pid, convErr := strconv.Atoi(strings.TrimSpace(string(data))); convErr == nil {
				return pid, nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}

	return 0, fmt.Errorf("timed out waiting for pidfile '%s'", path)
}

// writeHandleState persists a config.QEMUHandle so a later, separate process
// invocation (astrona submit, astrona destroy) can rediscover this VM.
func writeHandleState(h *config.QEMUHandle) error {
	data, err := json.MarshalIndent(h, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal qemu VM state: %w", err)
	}

	statePath := filepath.Join(h.StateDir, "handle.json")
	if err := os.WriteFile(statePath, data, 0600); err != nil {
		return fmt.Errorf("failed to write qemu VM state file: %w", err)
	}

	return nil
}

// ProcessAlive checks whether pid refers to a live process, without sending
// a real signal (signal 0 is the standard "does this pid exist" probe).
func ProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}

	process, err := os.FindProcess(pid)
	if err != nil {
		return false
	}

	return process.Signal(syscall.Signal(0)) == nil
}

// ProcessStartTime returns an opaque identifier of when pid started, to be
// recorded next to a PID and compared later with SameProcess: the OS
// recycles PIDs, but a PID together with its start time names one process.
// Linux reads /proc (boot ID plus start tick, so it never matches across a
// reboot); elsewhere `ps -o lstart=` in a fixed locale and time zone. A
// variable so tests can stub it.
var ProcessStartTime = func(pid int) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	if runtime.GOOS == "linux" {
		return linuxProcessStartTime(pid)
	}
	cmd := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("failed to read start time of pid %d: %w", pid, err)
	}
	start := strings.Join(strings.Fields(string(out)), " ")
	if start == "" {
		return "", fmt.Errorf("no start time for pid %d", pid)
	}
	return start, nil
}

func linuxProcessStartTime(pid int) (string, error) {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return "", fmt.Errorf("failed to read start time of pid %d: %w", pid, err)
	}
	// The command name (field 2) is in parentheses and may contain spaces;
	// starttime is field 22, the 20th after the closing parenthesis.
	stat := string(data)
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return "", fmt.Errorf("unexpected /proc stat format for pid %d", pid)
	}
	fields := strings.Fields(stat[i+1:])
	if len(fields) < 20 {
		return "", fmt.Errorf("unexpected /proc stat format for pid %d", pid)
	}
	bootID, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(bootID)) + ":" + fields[19], nil
}

// recordStart is ProcessStartTime for a process just started, "" when it
// can't be read — SameProcess then falls back to a plain liveness check.
func recordStart(pid int) string {
	start, err := ProcessStartTime(pid)
	if err != nil {
		return ""
	}
	return start
}

// SameProcess reports whether pid is alive and is still the process whose
// start time was recorded as start. With no recorded start (state written
// by an older version) it is only a liveness check. When the start time
// can't be read now, the process is not trusted.
func SameProcess(pid int, start string) bool {
	if !ProcessAlive(pid) {
		return false
	}
	if start == "" {
		return true
	}
	now, err := ProcessStartTime(pid)
	return err == nil && now == start
}

// VMRunning reports whether h's qemu process is still running — the same
// process CreateQEMUVM started, not one that inherited its PID.
func VMRunning(h *config.QEMUHandle) bool {
	return h != nil && SameProcess(h.PID, h.PIDStart)
}

// sshProbeTimeout bounds one readiness probe that should answer at once
// (`true`); ConnectTimeout alone does not cover a connection that is
// accepted but never completes the SSH handshake.
const sshProbeTimeout = 20 * time.Second

// sshRun runs remoteCmd on the VM over SSH, used only for internal
// readiness polling (waitForSSHReady) — actual lab scripts run through
// SSHExecutor. ssh is killed when ctx ends. An error from the remote
// command is an *exec.ExitError carrying its exit code (ssh's own failures
// exit 255).
func sshRun(ctx context.Context, h *config.QEMUHandle, remoteCmd string) error {
	return sshCommand(ctx, h, remoteCmd).Run()
}

// sshOutput is sshRun that also returns the remote command's combined
// stdout and stderr.
func sshOutput(ctx context.Context, h *config.QEMUHandle, remoteCmd string) (string, error) {
	out, err := sshCommand(ctx, h, remoteCmd).CombinedOutput()
	return string(out), err
}

// sshCommand builds the ssh command sshRun and sshOutput run.
func sshCommand(ctx context.Context, h *config.QEMUHandle, remoteCmd string) *exec.Cmd {
	args := append(sshopts.Unattended(5),
		"-i", h.SSHKeyPath,
		"-p", strconv.Itoa(h.SSHPort),
		"-o", "StrictHostKeyChecking=accept-new",
		"-o", "UserKnownHostsFile="+h.KnownHosts,
		"--", fmt.Sprintf("%s@%s", h.SSHUser, h.SSHHost),
		remoteCmd,
	)

	cmd := exec.CommandContext(ctx, "ssh", args...)
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// cloudInitAttemptTimeout bounds one `cloud-init status --wait` attempt.
// The command blocks until cloud-init is done, so without its own limit a
// session that stops making progress would hold the gate until the overall
// deadline; cut at this limit, the poll simply asks again.
const cloudInitAttemptTimeout = 60 * time.Second

// sshReadyTimeout is a new VM's whole readiness budget: SSH coming up and
// cloud-init finishing share it.
const sshReadyTimeout = 6 * time.Minute

// pollUntil retries check until it succeeds or ctx ends, returning the last
// error when ctx ends. Every attempt gets a context that ends with ctx (or
// after perAttempt, when that is sooner and non-zero), so a hanging attempt
// can't hold the poll past its deadline.
func pollUntil(ctx context.Context, perAttempt time.Duration, check func(ctx context.Context) error) error {
	var lastErr error

	for {
		attemptCtx, attemptCancel := ctx, context.CancelFunc(func() {})
		if perAttempt > 0 {
			attemptCtx, attemptCancel = context.WithTimeout(ctx, perAttempt)
		}
		err := check(attemptCtx)
		if err != nil && attemptCtx.Err() != nil {
			err = fmt.Errorf("%w (%w)", attemptCtx.Err(), err)
		}
		attemptCancel()
		if err == nil {
			return nil
		}
		lastErr = err

		select {
		case <-ctx.Done():
			return lastErr
		case <-time.After(2 * time.Second):
		}
	}
}

// waitForSSHReady blocks until the VM accepts SSH connections and cloud-init
// has finished provisioning it — the second gate requires the base image to
// actually have cloud-init installed, standard on official cloud images.
// Both gates share one deadline, timeout from now, and every SSH attempt is
// bounded on its own, so the wait ends on time even when a connection hangs
// or cloud-init never finishes. A cloud-init run that finished with only
// recoverable errors counts as ready; warn is told what they were.
func waitForSSHReady(h *config.QEMUHandle, timeout time.Duration, warn func(format string, a ...any)) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	if err := pollUntil(ctx, sshProbeTimeout, func(ctx context.Context) error { return sshRun(ctx, h, "true") }); err != nil {
		return fmt.Errorf("timed out after %s waiting for SSH to become available on %s:%d: %w", timeout, h.SSHHost, h.SSHPort, err)
	}

	if err := pollUntil(ctx, cloudInitAttemptTimeout, func(ctx context.Context) error {
		out, err := sshOutput(ctx, h, cloudInitWaitCmd)
		recoverable, err := cloudInitWaitResult(out, err)
		if err == nil && recoverable != "" {
			warn("cloud-init finished with recoverable errors on %s:%d; continuing:\n%s", h.SSHHost, h.SSHPort, recoverable)
		}
		return err
	}); err != nil {
		return fmt.Errorf("timed out after %s waiting for cloud-init to finish on %s:%d: %w", timeout, h.SSHHost, h.SSHPort, err)
	}

	return nil
}

// cloudInitWaitCmd blocks until cloud-init is done. --long adds the
// extended status and any recoverable errors to the output, for the warning
// when it exits 2.
const cloudInitWaitCmd = "cloud-init status --wait --long"

// cloudInitRecoverableExit is cloud-init status's exit code for "done, but
// with recoverable errors" (cloud-init 23.4+; 1 is a critical error). Some
// images exit with it on a boot that worked — Fedora Cloud 45 at times logs
// "Failed to set the hostname" and still ends up with the hostname set — so
// it must not hold the VM back.
const cloudInitRecoverableExit = 2

// cloudInitWaitResult decides whether a `cloud-init status --wait --long`
// attempt (its combined output and error) means cloud-init is done. Exit 0
// is ready. Exit 2 is ready only when the output says cloud-init is done;
// the returned text is then the recoverable errors to warn about (the whole
// output when it has no recoverable_errors section). Anything else —
// a critical error (exit 1), ssh failing (255), an attempt cut short — is
// returned as not ready, for the poll to try again.
func cloudInitWaitResult(out string, err error) (string, error) {
	if err == nil {
		return "", nil
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != cloudInitRecoverableExit {
		return "", err
	}
	if !cloudInitDone(out) {
		return "", fmt.Errorf("cloud-init exited %d but is not done: %w", cloudInitRecoverableExit, err)
	}

	text := strings.TrimSpace(out)
	if i := strings.Index(text, "recoverable_errors:"); i >= 0 {
		text = strings.TrimSpace(text[i:])
	}
	if text == "" {
		text = "(no details)"
	}
	return text, nil
}

// cloudInitDone reports whether cloud-init status output has a
// "status: done" line.
func cloudInitDone(out string) bool {
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "status: done" {
			return true
		}
	}
	return false
}

// prepareAArch64Firmware locates the edk2/AAVMF UEFI firmware and creates
// this VM's writable vars file, returning the pflash -drive args
// CreateQEMUVM should append. Only called when the guest arch is aarch64
// (-machine virt has no legacy BIOS, so booting it needs this regardless of
// guest OS — see locateAArch64Firmware).
func prepareAArch64Firmware(stateDir string) ([]string, error) {
	firmwareCode, err := locateAArch64Firmware()
	if err != nil {
		return nil, err
	}

	varsPath, err := createUEFIVars(firmwareCode, stateDir)
	if err != nil {
		return nil, err
	}

	return []string{
		"-drive", "if=pflash,format=raw,readonly=on,file=" + firmwareCode,
		"-drive", "if=pflash,format=raw,file=" + varsPath,
	}, nil
}

// buildQEMUArgs assembles the qemu-system-* command-line flags from an
// already-prepared VM: overlay disk, cloud-init seed, ssh port forward, any
// extra NICs (networks), and (for aarch64) the UEFI pflash drives from
// prepareAArch64Firmware.
//
// display picks between two different launch shapes, not just a flag:
//   - headless (display=false): "-display none -daemonize -pidfile ...".
//     qemu forks itself into the background after initializing; CreateQEMUVM
//     recovers the PID by polling pidfilePath (see readPidfile).
//   - GUI (display=true): no "-display"/"-daemonize"/"-pidfile" at all — qemu
//     opens its normal platform window (cocoa/gtk/sdl) and CreateQEMUVM
//     backgrounds it itself instead (detached via SysProcAttr, PID taken
//     straight from cmd.Process.Pid). -daemonize forks *after* the GUI
//     toolkit has already initialized a window and event loop, which is
//     unsafe/flaky for at least Cocoa on macOS — so the GUI path never
//     daemonizes, it's detached the other way instead.
func buildQEMUArgs(processName, machineType, accel string, cpus, memoryMB int, firmwareArgs []string, overlayPath, seedPath string, extraDisks []qemuExtraDiskSpec, sshPort int, mgmtMAC string, networks []QEMUNetworkSpec, display bool, pidfilePath, consolePath string) []string {
	args := []string{
		"-name", processName,
		"-machine", machineType,
		"-accel", accel,
		"-cpu", "max",
		"-smp", strconv.Itoa(cpus),
		"-m", strconv.Itoa(memoryMB),
	}
	args = append(args, firmwareArgs...)
	// Every block device is wired up the same explicit way — a -drive
	// (if=none, so qemu doesn't auto-attach a device for it) plus an
	// explicit -device virtio-blk-pci — and all of them are emitted here,
	// consecutively, before any other -device. This is what makes guest
	// disk naming deterministic: Linux names virtio-blk disks vda, vdb,
	// vdc... in ascending PCI-address probe order, and qemu assigns PCI
	// slots to consecutive -device entries in command-line order within a
	// single realize pass. Mixing the -drive if=virtio shorthand (used for
	// the main/seed disks before) with explicit -device entries (used for
	// extra disks) realized them in different passes, so an extra disk
	// could grab a lower slot than the overlay and steal vda — labs then
	// can't trust that the boot disk is vda. bootindex pins boot order
	// independently of naming. serial is a virtio-blk device property, not
	// a block-format option the -drive if=virtio shorthand accepts (qemu
	// rejects it with "Block format 'qcow2' does not support the option
	// 'serial'").
	args = append(args,
		"-drive", "file="+overlayPath+",if=none,id=maindisk,format=qcow2",
		"-device", "virtio-blk-pci,drive=maindisk,bootindex=1",
		"-drive", "file="+seedPath+",if=none,id=seeddisk,format=raw,readonly=on",
		"-device", "virtio-blk-pci,drive=seeddisk",
	)
	for i, d := range extraDisks {
		driveID := fmt.Sprintf("extradisk%d", i)
		args = append(args, "-drive", fmt.Sprintf("file=%s,if=none,id=%s,format=%s", d.Path, driveID, d.Format))
		deviceArg := "virtio-blk-pci,drive=" + driveID
		if d.Serial != "" {
			deviceArg += ",serial=" + d.Serial
		}
		args = append(args, "-device", deviceArg)
	}
	args = append(args,
		"-netdev", fmt.Sprintf("user,id=net0,hostfwd=tcp:127.0.0.1:%d-:22", sshPort),
		"-device", "virtio-net-pci,netdev=net0,mac="+mgmtMAC,
	)
	// Each entry in networks is an additional NIC on a loopback TCP socket,
	// not qemu's own "user" backend — that's what lets a segment's two VMs
	// (see ResolveNetworkTopology) reach each other directly, which "user"
	// networking never allows (it's a private, host-only NAT segment per
	// VM). "listen"/"connect" here mirror the role ResolveNetworkTopology
	// already assigned this NIC; both sides always bind/connect to
	// 127.0.0.1, so this traffic never reaches a real NIC/LAN.
	for i, n := range networks {
		devID := fmt.Sprintf("net%d", i+1)
		netdevOpt := fmt.Sprintf("socket,id=%s,connect=127.0.0.1:%d", devID, n.Port)
		if n.Role == "listen" {
			netdevOpt = fmt.Sprintf("socket,id=%s,listen=127.0.0.1:%d", devID, n.Port)
		}
		args = append(args,
			"-netdev", netdevOpt,
			"-device", fmt.Sprintf("virtio-net-pci,netdev=%s,mac=%s", devID, n.MAC),
		)
	}
	args = append(args, "-serial", "file:"+consolePath)

	if display {
		return args
	}

	return append(args, "-display", "none", "-daemonize", "-pidfile", pidfilePath)
}

// CreateQEMUVM boots a new VM for clusterName: acquires and checksum-verifies
// the base image, creates a disposable overlay disk, generates an ephemeral
// SSH key, builds a cloud-init seed (wiring in any extra NICs from
// networks), launches qemu-system-* detached in the background, and waits
// for it to become SSH-ready.
//
// labName is the lab's own name — equal to clusterName for a single-VM lab,
// but the shared, un-suffixed lab name for a multi-VM one (clusterName there
// is "<labName>-<vm.Name>", see createMultiQEMUEnvironment). It's folded
// into this VM's own NIC MACs (deriveMAC) so they stay unique per lab.
//
// networks is this VM's own slice of a whole-lab resolution
// (ResolveNetworkTopology, called once up front by the caller — CreateEnvironment
// — since assigning listen/connect roles needs to see every VM in the lab
// at once, not just this one) — nil for a VM with no networks: entries.
//
// trust is this VM's own entry in a whole-lab resolution (ResolveInterVMTrust,
// same call-once-up-front reasoning as networks) — nil for a lab that never
// calls ResolveInterVMTrust (a single-VM lab, where sshAccess is
// meaningless).
//
// On any failure after the already-running check — including a VM that
// launches but never becomes SSH-ready — the run's qemu process and state
// dir are removed again (cleanupVMRun) and no handle is returned.
func CreateQEMUVM(clusterName, labName, baseDir string, cfg *config.QEMUConfig, networks []QEMUNetworkSpec, trust *InterVMTrust, rep *ui.Reporter) (_ *config.QEMUHandle, retErr error) {
	// Refuse to launch a second VM on top of an already-running one: nothing
	// below this point checks for an existing process, so without this guard
	// a repeat `astrona run` (no `astrona destroy` in between) silently
	// orphans the previous qemu process — it keeps running, invisible to
	// `astrona list`/`astrona destroy` the moment handle.json is overwritten
	// with the new instance's PID/port, wasting host resources and (via
	// leftover known_hosts entries from a now-vanished VM) sometimes
	// surfacing later as a confusing "host key verification failed" on
	// `astrona ssh`.
	if existing, err := LoadQEMUHandle(clusterName); err == nil {
		return nil, fmt.Errorf("qemu VM for lab '%s' is already running (pid %d, ssh %s@%s:%d) — run 'astrona ssh' to connect to it or 'astrona destroy' to tear it down before starting a new one", clusterName, existing.PID, existing.SSHUser, existing.SSHHost, existing.SSHPort)
	}

	arch := normalizeArch(cfg.Arch)

	stateDir, err := qemuStateDir(clusterName)
	if err != nil {
		return nil, err
	}

	// From here on a failure leaves nothing behind: no disks, keys, seed,
	// pidfile or handle.json, and no qemu process. Nothing has been handed
	// to the caller to `astrona destroy` yet. The pidfile is only consulted
	// once qemu has been launched, so a stale one from an earlier run never
	// names the process to stop.
	var (
		launched bool
		pid      int
		pidStart string
	)
	defer func() {
		if retErr == nil {
			return
		}
		if launched && pid == 0 {
			pid = readPidfileNow(filepath.Join(stateDir, qemuPidfileName))
			pidStart = recordStart(pid)
		}
		if err := cleanupVMRun(clusterName, pid, pidStart, rep); err != nil {
			rep.Warn("could not clean up after qemu VM %q failed to start: %s", clusterName, err)
		}
	}()

	tImg := rep.Step("Acquire base image")
	qemuPath, err := DetectQEMUBinary(arch)
	if err != nil {
		return nil, tImg.Fail(err)
	}
	accel := DetectAccelerator(arch, rep)

	basePath, baseCleanup, err := acquireBaseImage(cfg.Image, baseDir, stateDir, arch, tImg.Output(), rep)
	if err != nil {
		return nil, tImg.Fail(err)
	}
	defer baseCleanup()

	absBase, err := filepath.Abs(basePath)
	if err != nil {
		return nil, tImg.Fail(fmt.Errorf("failed to resolve absolute path for base image: %w", err))
	}
	tImg.Done()

	tDisk := rep.Step("Create disks")
	overlayPath, err := createOverlayDisk(absBase, stateDir, cfg.DiskSizeGB, tDisk.Output(), rep)
	if err != nil {
		return nil, tDisk.Fail(err)
	}

	extraDisks, err := resolveExtraDisks(stateDir, cfg.ExtraDisks, tDisk.Output())
	if err != nil {
		return nil, tDisk.Fail(err)
	}
	tDisk.Done()

	tSeed := rep.Step("Generate SSH keys and cloud-init seed")
	privKeyPath, pubKey, err := generateEphemeralSSHKey(stateDir, studentKeyFilename, tSeed.Output())
	if err != nil {
		return nil, tSeed.Fail(err)
	}

	adminKeyPath, adminPubKey, err := generateEphemeralSSHKey(stateDir, adminKeyFilename, tSeed.Output())
	if err != nil {
		return nil, tSeed.Fail(err)
	}

	mgmtMAC := deriveMAC(labName, clusterName, "mgmt")

	seedPath, err := buildCloudInitSeed(stateDir, clusterName, pubKey, adminPubKey, cfg.SSHPasswordAuth, mgmtMAC, networks, trust, tSeed.Output())
	if err != nil {
		return nil, tSeed.Fail(err)
	}
	tSeed.Done()

	sshPort := cfg.SSHPort
	if sshPort == 0 {
		p, err := pickFreePort()
		if err != nil {
			return nil, err
		}
		sshPort = p
	}

	cpus := cfg.CPUs
	if cpus <= 0 {
		cpus = 2
	}
	memoryMB := cfg.MemoryMB
	if memoryMB <= 0 {
		memoryMB = 2048
	}

	pidfilePath := filepath.Join(stateDir, qemuPidfileName)
	consolePath := filepath.Join(stateDir, "console.log")
	os.Remove(pidfilePath)

	tLaunch := rep.Step("Launch VM (arch=%s accel=%s ssh-port=%d nics=%d)", arch, accel, sshPort, 1+len(networks))

	machineType := "q35"
	var firmwareArgs []string

	if arch == "aarch64" {
		machineType = "virt"

		fwArgs, err := prepareAArch64Firmware(stateDir)
		if err != nil {
			return nil, tLaunch.Fail(err)
		}
		firmwareArgs = fwArgs
	}

	// Prefixed only for the qemu process's own -name (what `ps`/the window
	// title show, so an astrona-managed VM is identifiable at the OS level
	// among any other qemu processes on the machine) — the same relationship
	// kind has between a cluster's plain name and its "kind-<name>"
	// kubeconfig context. Every astrona-facing name (this function's
	// clusterName param, `astrona list`/`astrona ssh`/`astrona destroy`,
	// config.QEMUHandle.ClusterName, the state dir) stays unprefixed.
	processName := qemuProcessName(clusterName)

	args := buildQEMUArgs(processName, machineType, accel, cpus, memoryMB, firmwareArgs, overlayPath, seedPath, extraDisks, sshPort, mgmtMAC, networks, cfg.Display, pidfilePath, consolePath)

	cmd := exec.Command(qemuPath, args...)
	launchOut := tLaunch.Output()
	cmd.Stdout = launchOut
	cmd.Stderr = launchOut

	launched = true
	if cfg.Display {
		// Detach qemu into its own session so it isn't tied to astrona's
		// process group/controlling terminal — it must keep running (and
		// its window stay open) after `astrona run` returns, the same
		// non-blocking end result -daemonize gives the headless path.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return nil, tLaunch.Fail(fmt.Errorf("failed to launch qemu VM: %w", err))
		}
		pid = cmd.Process.Pid
		pidStart = recordStart(pid)
		// Reaped as soon as it exits, so a stopped qemu doesn't linger as
		// a zombie that still answers liveness checks while astrona runs.
		go func() { _ = cmd.Wait() }()
		if err := os.WriteFile(pidfilePath, []byte(strconv.Itoa(pid)), 0600); err != nil {
			return nil, tLaunch.Fail(fmt.Errorf("failed to write qemu pidfile: %w", err))
		}
	} else {
		if err := cmd.Run(); err != nil {
			return nil, tLaunch.Fail(fmt.Errorf("failed to launch qemu VM: %w", err))
		}
		p, err := readPidfile(pidfilePath, 5*time.Second)
		if err != nil {
			return nil, tLaunch.Fail(fmt.Errorf("qemu started but pidfile was not written: %w", err))
		}
		pid = p
		pidStart = recordStart(pid)
	}

	networkStatus := make([]config.QEMUNetworkStatus, len(networks))
	for i, n := range networks {
		networkStatus[i] = config.QEMUNetworkStatus{Name: n.Name, IP: n.IP, MAC: n.MAC}
	}

	handle := &config.QEMUHandle{
		ClusterName:  clusterName,
		LabName:      labName,
		PID:          pid,
		PIDStart:     pidStart,
		SSHHost:      "127.0.0.1",
		SSHPort:      sshPort,
		SSHUser:      qemuSSHUser,
		SSHKeyPath:   privKeyPath,
		AdminUser:    adminSSHUser,
		AdminKeyPath: adminKeyPath,
		KnownHosts:   filepath.Join(stateDir, "known_hosts"),
		StateDir:     stateDir,
		StartedAt:    time.Now(),
		Networks:     networkStatus,
	}

	if err := writeHandleState(handle); err != nil {
		return nil, tLaunch.Fail(err)
	}
	tLaunch.Done()

	tWait := rep.Step("Wait for VM to become SSH-ready")
	if err := waitForSSHReady(handle, sshReadyTimeout, rep.Warn); err != nil {
		// The console log goes with the state dir; keep its end in the
		// run log so a VM that never booted can still be diagnosed.
		writeConsoleTail(tWait.Output(), consolePath, 40)
		return nil, tWait.Fail(fmt.Errorf("VM launched but did not become ready: %w", err))
	}
	tWait.Done()

	return handle, nil
}

// LoadQEMUHandle rediscovers an already-running VM for clusterName from its
// persisted state — used by `astrona submit`/`astrona destroy` which run in
// a separate process from the `astrona run` that created the VM.
func LoadQEMUHandle(clusterName string) (*config.QEMUHandle, error) {
	stateDir, err := qemuStateDir(clusterName)
	if err != nil {
		return nil, err
	}

	statePath := filepath.Join(stateDir, "handle.json")
	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("no running qemu VM found for lab '%s' — run 'astrona run' first", clusterName)
		}
		return nil, fmt.Errorf("failed to read qemu VM state: %w", err)
	}

	var h config.QEMUHandle
	if err := json.Unmarshal(data, &h); err != nil {
		return nil, fmt.Errorf("failed to parse qemu VM state: %w", err)
	}

	if !VMRunning(&h) {
		return nil, fmt.Errorf("qemu VM for lab '%s' is not running (stale state, pid %d is gone or no longer this VM) — run 'astrona run' again", clusterName, h.PID)
	}

	return &h, nil
}

// DestroyQEMUVM tears down clusterName's VM through cleanupVMRun: stops its
// qemu process (only while it is still that VM's) and removes the whole
// per-lab state dir (disks, cloud-init seed, ephemeral SSH keys, pidfile,
// console log — none of it should outlive the VM). A no-op, not an error,
// if no VM state is found — matches cmd_down.go's existing best-effort
// teardown posture for kind. A non-empty state dir without handle.json was
// left by an older astrona (or a run killed before it saved its handle):
// removeLegacyState removes it unless its qemu process is still running.
// Callers hold the lab's mutation lock, so no current run is provisioning it.
func DestroyQEMUVM(clusterName string, rep *ui.Reporter) error {
	stateDir, err := qemuStateDir(clusterName)
	if err != nil {
		return err
	}

	statePath := filepath.Join(stateDir, "handle.json")
	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			if os.Remove(stateDir) == nil { // succeeds only when empty
				rep.Info("No qemu VM state found for '%s', nothing to tear down.", clusterName)
				return nil
			}
			return removeLegacyState(clusterName, rep)
		}
		return fmt.Errorf("failed to read qemu VM state: %w", err)
	}

	// An unreadable handle.json must not strand the VM's state for good:
	// fall back to the pidfile, which cleanupVMRun only trusts after the
	// same command-line check.
	var h config.QEMUHandle
	if err := json.Unmarshal(data, &h); err != nil {
		rep.Warn("saved state of qemu VM %q is unreadable (%s) — using its pidfile instead", clusterName, err)
		h = config.QEMUHandle{PID: readPidfileNow(filepath.Join(stateDir, qemuPidfileName))}
	}

	t := rep.Step("Tear down qemu VM %q", clusterName)
	if err := cleanupVMRun(clusterName, h.PID, h.PIDStart, rep); err != nil {
		return t.Fail(err)
	}
	t.Done()
	return nil
}

// cleanupVMRun is the one teardown for everything a VM run leaves behind,
// used by every exit path: a CreateQEMUVM that fails part-way (including a
// VM that never becomes SSH-ready) and DestroyQEMUVM — so destroy, reset
// and the multi-VM rollback too. It stops pid, but only while it is still
// the qemu process started for clusterName (its -name matches and, when
// pidStart is recorded, its start time too), then removes clusterName's
// state dir. The dir is derived from clusterName, never read from saved
// state, and holds only that VM's per-run files: base images and the
// shared image cache live elsewhere and are never touched.
func cleanupVMRun(clusterName string, pid int, pidStart string, rep *ui.Reporter) error {
	base, err := QEMUBaseDir()
	if err != nil {
		return err
	}
	stateDir, err := labDirWithin(base, clusterName)
	if err != nil {
		return err
	}

	stopVMProcess(clusterName, pid, pidStart, rep)

	if err := os.RemoveAll(stateDir); err != nil {
		return fmt.Errorf("failed to remove qemu state dir '%s': %w", stateDir, err)
	}
	return nil
}

// stopVMProcess sends pid SIGTERM (a forceful kill after 5s) when it is
// still clusterName's qemu process. A PID can outlive the VM (crash, host
// reboot) and be reused by an unrelated process, so anything else — or
// anything that can't be checked — is left alone.
func stopVMProcess(clusterName string, pid int, pidStart string, rep *ui.Reporter) {
	if pid <= 0 || !ProcessAlive(pid) {
		return
	}
	h := config.QEMUHandle{PID: pid, PIDStart: pidStart}
	cmdline, err := processCommandLine(pid)
	if err != nil || !isQEMUProcessFor(cmdline, qemuProcessName(clusterName)) || !VMRunning(&h) {
		rep.Warn("pid %d recorded for qemu VM %q is no longer that VM's qemu process — not signalling it, just removing the state", pid, clusterName)
		return
	}

	process, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	_ = process.Signal(syscall.SIGTERM)
	for i := 0; i < 50; i++ {
		if !VMRunning(&h) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	_ = process.Kill()
}

// qemuPidfileName is qemu's -pidfile inside a VM's state dir.
const qemuPidfileName = "qemu.pid"

// writeConsoleTail copies the last n lines of the serial console log at
// path to out, if there is one.
func writeConsoleTail(out io.Writer, path string, n int) {
	data, err := os.ReadFile(path)
	text := strings.TrimRight(string(data), "\n")
	if err != nil || strings.TrimSpace(text) == "" {
		return
	}
	lines := strings.Split(text, "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	fmt.Fprintf(out, "last %d line(s) of the VM console:\n%s\n", len(lines), strings.Join(lines, "\n"))
}

// readPidfileNow reads qemu's pidfile once: 0 when it is missing or holds
// no PID.
func readPidfileNow(path string) int {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0
	}
	return pid
}

// qemuProcessName is the `-name` CreateQEMUVM gives clusterName's qemu
// process — also how DestroyQEMUVM recognises that process again.
func qemuProcessName(clusterName string) string {
	return "astrona-" + clusterName
}

// processCommandLine returns pid's full command line via `ps` (same flags
// on macOS and Linux; -ww stops it truncating to the terminal width). A
// variable so tests can stub it.
var processCommandLine = func(pid int) (string, error) {
	out, err := exec.Command("ps", "-ww", "-o", "command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return "", fmt.Errorf("failed to read command line of pid %d: %w", pid, err)
	}
	return strings.TrimSpace(string(out)), nil
}

// isQEMUProcessFor reports whether cmdline is a qemu-system process started
// with "-name processName" — i.e. the VM CreateQEMUVM launched, not some
// unrelated process that inherited its PID.
func isQEMUProcessFor(cmdline, processName string) bool {
	if !strings.Contains(cmdline, "qemu-system") {
		return false
	}
	fields := strings.Fields(cmdline)
	for i := 0; i+1 < len(fields); i++ {
		if fields[i] == "-name" && fields[i+1] == processName {
			return true
		}
	}
	return false
}

// listProcessCommandLines returns every process's full command line via
// `ps` (same flags on macOS and Linux). A variable so tests can stub it.
var listProcessCommandLines = func() ([]string, error) {
	out, err := exec.Command("ps", "-A", "-ww", "-o", "command=").Output()
	if err != nil {
		return nil, fmt.Errorf("failed to list processes: %w", err)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n"), nil
}

// VMProcessAlive reports whether a qemu process started for clusterName
// (qemu-system with -name astrona-<clusterName>, the same check
// stopVMProcess uses) is running. It needs no saved PID, so it also covers
// state dirs from older astrona versions that wrote no handle.json. An
// error means the answer is unknown and the VM must be treated as alive.
func VMProcessAlive(clusterName string) (bool, error) {
	if err := config.ValidateName(clusterName); err != nil {
		return false, fmt.Errorf("qemu lab name: %w", err)
	}
	cmdlines, err := listProcessCommandLines()
	if err != nil {
		return false, err
	}
	name := qemuProcessName(clusterName)
	for _, cmdline := range cmdlines {
		if isQEMUProcessFor(cmdline, name) {
			return true, nil
		}
	}
	return false, nil
}

// LegacyStateExists reports whether clusterName has a VM state dir without
// handle.json — what older astrona versions left behind, disks included.
// Such a dir is a real directory under the qemu state root, never a
// symlink. Nothing is created.
func LegacyStateExists(clusterName string) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	dir, err := labDirWithin(filepath.Join(home, apphome.Name(), "qemu"), clusterName)
	if err != nil {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	_, err = os.Lstat(filepath.Join(dir, "handle.json"))
	return os.IsNotExist(err)
}

// removeLegacyState removes clusterName's VM state dir that has no
// handle.json (see LegacyStateExists). The caller holds the lab's mutation
// lock, so no current run is provisioning it. A dir whose qemu process is
// still running — or can't be checked — is left in place with an error,
// and a symlink is refused rather than followed.
func removeLegacyState(clusterName string, rep *ui.Reporter) error {
	base, err := QEMUBaseDir()
	if err != nil {
		return err
	}
	dir, err := labDirWithin(base, clusterName)
	if err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("refusing to remove qemu state '%s': not a directory (symlinks are never followed)", dir)
	}
	if _, err := os.Lstat(filepath.Join(dir, "handle.json")); !os.IsNotExist(err) {
		return fmt.Errorf("qemu state '%s' has a handle.json — use DestroyQEMUVM", dir)
	}
	alive, err := VMProcessAlive(clusterName)
	if err != nil {
		return fmt.Errorf("kept qemu state '%s': could not check for its qemu process: %w", dir, err)
	}
	if alive {
		return fmt.Errorf("kept qemu state '%s': a qemu process named %s is still running; stop it, then destroy again", dir, qemuProcessName(clusterName))
	}
	t := rep.Step("Remove qemu VM state %q left by an older Astrona", clusterName)
	root, err := os.OpenRoot(base)
	if err != nil {
		return t.Fail(err)
	}
	defer root.Close()
	if err := root.RemoveAll(clusterName); err != nil {
		return t.Fail(fmt.Errorf("failed to remove qemu state dir '%s': %w", dir, err))
	}
	t.Done()
	return nil
}

// StateExists reports whether qemu lab name has a state dir with a
// handle.json — checked directly, unlike qemuStateDir, which creates the
// dir as a side effect.
func StateExists(name string) bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	dir, err := labDirWithin(filepath.Join(home, apphome.Name(), "qemu"), name)
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(dir, "handle.json"))
	return err == nil
}

// MultiVMs are the VMs (cluster names, sorted) of multi-VM qemu lab
// labName that have state — running or not — as recorded in their
// handle.json. Empty for a single-VM lab, whose one VM is labName itself.
func MultiVMs(labName string) []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	base := filepath.Join(home, apphome.Name(), "qemu")
	entries, err := os.ReadDir(base)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !e.IsDir() || e.Name() == labName {
			continue
		}
		data, err := os.ReadFile(filepath.Join(base, e.Name(), "handle.json"))
		if err != nil {
			continue
		}
		var h config.QEMUHandle
		if json.Unmarshal(data, &h) != nil || h.LabName != labName || h.ClusterName != e.Name() {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}
