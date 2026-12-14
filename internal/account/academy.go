package account

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

var (
	// ErrNotCrew: the site won't hand out a private lab because the
	// signed-in account isn't docked crew of that Mothership (or there is
	// no Mothership by that name).
	ErrNotCrew = errors.New("not crew of that Mothership")
	// ErrPlanRequired: the Mothership's plan doesn't include private labs
	// (now or any more, after a downgrade). Nothing is deleted: an upgrade
	// brings them back.
	ErrPlanRequired = errors.New("the Mothership's plan doesn't include private labs")
	// ErrLabChanged: the private lab was changed after it was downloaded.
	ErrLabChanged = errors.New("the private lab changed")
)

// academyMaxResponse bounds a private lab's answer: the site allows a few
// MB of files, sent as JSON strings.
const academyMaxResponse = 16 << 20

// AcademyLab is GET {site}/api/cli/academy-labs/{mothership}/{lab}: a
// Mothership's published private lab, its files keyed by path relative to
// the lab directory (config.yaml among them).
type AcademyLab struct {
	MothershipSlug string            `json:"mothership_slug"`
	Name           string            `json:"name"`
	Lab            string            `json:"lab"`
	Title          string            `json:"title"`
	Digest         string            `json:"digest"`
	UpdatedAt      string            `json:"updated_at"`
	Files          map[string]string `json:"files"`
}

// GetAcademyLab fetches the private lab mothership/lab for cr's account.
// A rejected access token is renewed once and the request retried.
func (c *Client) GetAcademyLab(ctx context.Context, s Store, cr *Credentials, mothership, lab string) (*AcademyLab, error) {
	get := func(creds *Credentials) (*AcademyLab, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, academyURL(creds.Site, mothership, lab, ""), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+creds.AccessToken)
		var out AcademyLab
		if _, err := c.signed(req, creds.key, creds.AccessToken, &out, academyMaxResponse); err != nil {
			return nil, err
		}
		return &out, nil
	}
	out, err := get(cr)
	var he *httpError
	if errors.As(err, &he) && he.Status == http.StatusUnauthorized {
		renewed, rerr := c.Renew(ctx, s, cr)
		if rerr != nil {
			if errors.Is(rerr, ErrSignedOut) {
				return nil, rerr
			}
			return nil, fmt.Errorf("%s didn't accept your sign-in and it couldn't be renewed: %w", cr.Site, rerr)
		}
		out, err = get(renewed)
	}
	if err == nil {
		return out, nil
	}
	return nil, academyError(err, cr.Site, "fetch the private lab")
}

func academyURL(site, mothership, lab, suffix string) string {
	return site + "/api/cli/academy-labs/" + url.PathEscape(mothership) + "/" + url.PathEscape(lab) + suffix
}

// academyError maps an academy-labs answer to the Err* above, with the
// site's message.
func academyError(err error, site, what string) error {
	if IsProofError(err) || errors.Is(err, ErrSessionGone) {
		return err
	}
	var he *httpError
	if !errors.As(err, &he) {
		return fmt.Errorf("could not reach %s to %s: %w", site, what, err)
	}
	switch {
	case he.Status == http.StatusUnauthorized:
		return fmt.Errorf("the Astrona site %s didn't accept your sign-in: %w", site, ErrSignedOut)
	case he.Status == http.StatusForbidden && he.Code == "plan_required":
		return withMessage(ErrPlanRequired, he.Message)
	case he.Status == http.StatusForbidden:
		return withMessage(ErrNotCrew, he.Message)
	case he.Status == http.StatusNotFound:
		return withMessage(ErrUnknownLab, he.Message)
	case he.Status == http.StatusConflict && he.Code == "lab_changed":
		return withMessage(ErrLabChanged, he.Message)
	case he.Status == http.StatusTooManyRequests:
		return withMessage(ErrTooManySessions, he.Message)
	case he.Status == http.StatusUnprocessableEntity:
		return withMessage(ErrUnknownLab, he.Message)
	}
	return fmt.Errorf("%s couldn't %s (%w)", site, what, he)
}
