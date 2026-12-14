package labops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"astrona/internal/account"
	"astrona/internal/apphome"
	"astrona/internal/config"
	"astrona/internal/trust"
)

// A Mothership's private labs (Astrona Business Academy) are named
// <mothership-slug>/<lab-name>: two lower-case segments. Official catalog
// labs (ATS014/section-010/module-01/lab-02) never look like that.
var (
	academySegment = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	academyFileSeg = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,99}$`)
)

// academyMarker sits beside a downloaded private lab's files: which site
// and lab they are, and the digest the site sent. Its leading dot keeps it
// out of the lab's own file names.
const academyMarker = ".astrona-academy.json"

// academyMaxFiles bounds what one private lab may write here.
const academyMaxFiles = 2000

// IsAcademyLab reports whether name is a private lab name
// (<mothership-slug>/<lab-name>).
func IsAcademyLab(name string) bool {
	slug, lab, ok := strings.Cut(name, "/")
	return ok && academySegment.MatchString(slug) && academySegment.MatchString(lab)
}

// AcademyDir is where the private lab name is kept on this machine:
// ~/.astrona/academy/<mothership-slug>/<lab-name>.
func AcademyDir(name string) (string, error) {
	if !IsAcademyLab(name) {
		return "", fmt.Errorf("%q is not a <mothership>/<lab> name", name)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to resolve user home dir: %w", err)
	}
	slug, lab, _ := strings.Cut(name, "/")
	return filepath.Join(home, apphome.Name(), "academy", slug, lab), nil
}

type academyInfo struct {
	Site   string `json:"site"`
	Lab    string `json:"lab"`
	Title  string `json:"title,omitempty"`
	Digest string `json:"digest"`
}

// FetchAcademyLab downloads the private lab name for acct's account (only
// docked crew of its Mothership get it) and writes its files to
// AcademyDir, replacing an older copy. It returns that directory.
func FetchAcademyLab(ctx context.Context, acct *Account, command, name string) (string, error) {
	if acct == nil {
		return "", academyNotSignedIn(account.ErrSignedOut, command, name)
	}
	slug, labName, _ := strings.Cut(name, "/")
	lab, err := acct.Client.GetAcademyLab(ctx, acct.Store, acct.Creds, slug, labName)
	if err != nil {
		return "", AcademyLabError(err, acct.Creds.Site, command, name)
	}
	if len(lab.Files) == 0 || len(lab.Files) > academyMaxFiles {
		return "", fmt.Errorf("%s sent the private lab %s with %d files — nothing was written", acct.Creds.Site, name, len(lab.Files))
	}
	if _, ok := lab.Files["config.yaml"]; !ok {
		return "", fmt.Errorf("%s sent the private lab %s without a config.yaml — nothing was written", acct.Creds.Site, name)
	}
	if got := academyDigest(lab.Files); got != lab.Digest {
		return "", fmt.Errorf("%s sent the private lab %s with files that don't match its digest — nothing was written", acct.Creds.Site, name)
	}
	dir, err := AcademyDir(name)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return "", err
	}
	// Written to a fresh directory, then swapped in: a failed download never
	// leaves half a lab behind.
	tmp, err := os.MkdirTemp(filepath.Dir(dir), "."+labName+"-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	for path, content := range lab.Files {
		if err := checkAcademyPath(path); err != nil {
			return "", fmt.Errorf("%s sent the private lab %s with a file %q that can't be written (%w) — nothing was written", acct.Creds.Site, name, path, err)
		}
		target, err := config.JoinWithinBaseDir(tmp, filepath.FromSlash(path))
		if err != nil {
			return "", err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return "", err
		}
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			return "", err
		}
	}
	info, err := json.Marshal(academyInfo{Site: acct.Creds.Site, Lab: name, Title: SanitizeLine(lab.Title), Digest: lab.Digest})
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(tmp, academyMarker), info, 0o600); err != nil {
		return "", err
	}
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return "", err
	}
	return dir, nil
}

// checkAcademyPath accepts a relative path of plain segments (no "..", no
// hidden files, no absolute path) — what the site itself accepts.
func checkAcademyPath(path string) error {
	parts := strings.Split(path, "/")
	if len(parts) > 10 {
		return errors.New("too deep")
	}
	for _, p := range parts {
		if !academyFileSeg.MatchString(p) || p == "." || p == ".." {
			return errors.New("not a plain relative path")
		}
	}
	return nil
}

// academyDigest is the site's digest of a private lab: SHA-256 over each
// path and content, NUL-terminated, in path order.
func academyDigest(files map[string]string) string {
	paths := make([]string, 0, len(files))
	for p := range files {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	h := sha256.New()
	for _, p := range paths {
		h.Write([]byte(p))
		h.Write([]byte{0})
		h.Write([]byte(files[p]))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// readAcademyLab reads the downloaded private lab in dir: its marker and the
// digest of the files as they are on disk now.
func readAcademyLab(dir string) (academyInfo, string, error) {
	var info academyInfo
	data, err := os.ReadFile(filepath.Join(dir, academyMarker))
	if err != nil {
		return info, "", fmt.Errorf("this private lab's download is incomplete — run it again to fetch it: %w", err)
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return info, "", fmt.Errorf("this private lab's download is damaged — run it again to fetch it: %w", err)
	}
	// Read through an os.Root: nothing outside dir is followed.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return info, "", err
	}
	defer root.Close()
	files := map[string]string{}
	err = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || path == academyMarker {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		b, err := root.ReadFile(path)
		if err != nil {
			return err
		}
		files[path] = string(b)
		return nil
	})
	if err != nil {
		return info, "", err
	}
	return info, academyDigest(files), nil
}

// academyTrustSource pins a downloaded private lab to the digest of its
// files on disk, so it is approved once per version like a --git lab: the
// Mothership's crew wrote it, not Astrona.
func academyTrustSource(name, baseDir string) (*trust.Source, error) {
	info, digest, err := readAcademyLab(baseDir)
	if err != nil {
		return nil, err
	}
	return &trust.Source{Kind: "academy", Location: info.Site + "/" + name, Pin: "sha256:" + digest}, nil
}

// academyDigestFor is the digest the site sent with the downloaded private
// lab name ("" when it isn't downloaded), sent with its session so the site
// refuses one for a version since replaced.
func academyDigestFor(name string) string {
	dir, err := AcademyDir(name)
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, academyMarker))
	if err != nil {
		return ""
	}
	var info academyInfo
	if json.Unmarshal(data, &info) != nil {
		return ""
	}
	return info.Digest
}

// AcademyLabError turns a failed private-lab request into what to do next.
func AcademyLabError(err error, site, command, lab string) error {
	slug, _, _ := strings.Cut(lab, "/")
	switch {
	case errors.Is(err, account.ErrSignedOut):
		return academyNotSignedIn(err, command, lab)
	case errors.Is(err, account.ErrNotCrew):
		return fmt.Errorf("%s/%s is a private lab of the Mothership %q, and your account on %s isn't docked crew of it (%w). "+
			"Ask one of its officers to invite you, accept the invite on %s, then run \"astrona %s %s\" again — nothing was built",
			slug, strings.TrimPrefix(lab, slug+"/"), slug, site, err, site, command, lab)
	case errors.Is(err, account.ErrAcademyUnavailable):
		return fmt.Errorf("the Mothership %q has no Academy on %s right now (%w), so its private labs can't be run — nothing was built", slug, site, err)
	case errors.Is(err, account.ErrUnknownLab):
		return fmt.Errorf("the Mothership %q has no published private lab named %s (%w) — check the name in its Academy on %s; nothing was built", slug, lab, err, site)
	case errors.Is(err, account.ErrLabChanged):
		return fmt.Errorf("the private lab %s was changed on %s since it was downloaded (%w) — run \"astrona %s %s\" again to fetch the new version; nothing was built", lab, site, err, command, lab)
	}
	return LabSessionError(err, site, command, lab)
}

func academyNotSignedIn(cause error, command, lab string) error {
	reason := "You're not signed in to Astrona."
	if cause != account.ErrSignedOut { //nolint:errorlint // only the bare sentinel has no reason to show
		if r := strings.TrimSuffix(cause.Error(), ": "+account.ErrSignedOut.Error()); r != cause.Error() {
			reason = capitalize(r) + "."
		}
	}
	return fmt.Errorf("%s %s is a Mothership's private lab: only its crew can run it, so it needs your account. "+
		"Run `astrona login`, then \"astrona %s %s\" again — nothing was built", reason, lab, command, lab)
}
