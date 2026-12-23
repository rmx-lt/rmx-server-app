package transfer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// The releases of the autopilot on GitHub: the server stores the newest one by itself.

const (
	latestRelease = "https://api.github.com/repos/rmx-lt/rmx-mower-autopilot/releases/latest"
	// releaseCheck is far below the 60 requests per hour that GitHub allows without a login.
	releaseCheck = 10 * time.Minute
)

// FollowReleases looks for a new release until ctx ends. A failure is only a line in the log.
func (s *Service) FollowReleases(ctx context.Context) {
	tick := time.NewTicker(releaseCheck)
	defer tick.Stop()
	for {
		if err := s.SyncRelease(ctx, latestRelease); err != nil && ctx.Err() == nil {
			slog.Warn("looking for a firmware release failed", "error", err)
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return
		}
	}
}

// SyncRelease stores the image of the release at url, unless it is there. The
// release has the tag v<version> and the file rmx_mower_autopilot-<version>.bin. A file that is no good is
// not downloaded again. Only one call at a time.
func (s *Service) SyncRelease(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, uploadTime)
	defer cancel()
	body, err := fetch(ctx, url, 1<<20)
	if errors.Is(err, ErrNotFound) {
		return nil // no release yet
	}
	if err != nil {
		return err
	}
	var release struct {
		Tag    string `json:"tag_name"`
		Body   string `json:"body"`
		Assets []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return err
	}
	version := strings.TrimPrefix(release.Tag, "v")
	if _, err := firmwareSize(ctx, s.pool, version); !errors.Is(err, ErrNotFound) {
		return err // nil: it is there
	}
	file := firmwareProject + "-" + version + ".bin"
	for _, a := range release.Assets {
		if a.Name != file {
			continue
		}
		if a.ID == s.refused {
			return nil
		}
		refuse := func(err error) error {
			s.refused = a.ID
			return fmt.Errorf("the file %s of the release %s: %w", a.Name, release.Tag, err)
		}
		image, err := fetch(ctx, a.URL, MaxFirmwareBytes)
		if errors.Is(err, ErrTooLarge) {
			return refuse(err)
		}
		if err != nil {
			return err
		}
		inside, err := checkImage(image)
		if err == nil && inside != version {
			err = fmt.Errorf("the image has the version %s", inside)
		}
		if err != nil {
			return refuse(err)
		}
		s.uploading.Lock()
		defer s.uploading.Unlock()
		v, err := s.store(ctx, version, image, releaseNotes(release.Body), "GitHub")
		if err == nil {
			slog.Info("firmware release stored", "version", v.Version, "size", v.Size)
		}
		return err
	}
	return fmt.Errorf("the release %s has no file %s", release.Tag, file)
}

// releaseNotes is the text of a release as notes of a version.
func releaseNotes(text string) string {
	r := []rune(strings.TrimSpace(strings.ReplaceAll(strings.ToValidUTF8(text, ""), "\x00", "")))
	return string(r[:min(len(r), maxNotes)])
}

// fetch reads at most limit bytes of url. It returns ErrNotFound for a 404, and ErrTooLarge.
func fetch(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	switch {
	case res.StatusCode == http.StatusNotFound:
		return nil, ErrNotFound
	case res.StatusCode != http.StatusOK:
		return nil, fmt.Errorf("GitHub answers %s", res.Status)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err == nil && int64(len(body)) > limit {
		err = ErrTooLarge
	}
	return body, err
}
