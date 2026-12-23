package transfer

import (
	"testing"
	"time"

	"github.com/rmx-lt/rmx-server-app/internal/api"
	"github.com/rmx-lt/rmx-server-app/internal/core"
)

func TestHowAnUpdateStands(t *testing.T) {
	start := time.Unix(1794650000, 0)
	part := func(version string, sent int64, at time.Duration) api.FirmwareDownload {
		return api.FirmwareDownload{Version: version, Sent: sent, Size: 1000, SentAt: start.Add(at)}
	}
	code := "rolled_back"
	open, done, failed := core.Update{Open: true}, core.Update{Done: true}, core.Update{Error: &code}
	for name, c := range map[string]struct {
		update  core.Update
		part    api.FirmwareDownload
		want    string
		percent int64
	}{
		"no part":                     {open, api.FirmwareDownload{}, "waiting", 0},
		"a part of an earlier update": {open, part("dev-1", 1000, -time.Second), "waiting", 0},
		"a part of another version":   {open, part("dev-0", 500, time.Second), "waiting", 0},
		"some parts":                  {open, part("dev-1", 999, time.Second), "downloading", 99},
		"all parts":                   {open, part("dev-1", 1000, time.Second), "restarting", 100},
		"done after a server restart": {done, api.FirmwareDownload{}, "done", 100},
		"failed":                      {failed, part("dev-1", 500, time.Second), "failed", 50},
	} {
		c.update.Version, c.update.StartedAt = "dev-1", start
		u := updateOf(c.update, c.part)
		if u.Version != "dev-1" || u.State != c.want || u.Percent != c.percent || u.Error != c.update.Error {
			t.Errorf("%s: %+v", name, u)
		}
	}
}
