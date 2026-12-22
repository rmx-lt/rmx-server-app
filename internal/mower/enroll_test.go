package mower

import (
	"fmt"
	"strings"
	"testing"

	"github.com/rmx-lt/rmx-server-app/internal/api"
)

func TestUserCode(t *testing.T) {
	seen := map[string]bool{}
	for range 1000 {
		c := newUserCode()
		if got, ok := ParseUserCode(c); !ok || got != c || seen[c] {
			t.Fatal(c)
		}
		seen[c] = true
	}
	for _, typed := range []string{"WDJB-MJHT", "wdjbmjht", " wdjb - mjht "} {
		if got, ok := ParseUserCode(typed); !ok || got != "WDJBMJHT" {
			t.Errorf("%q: %q %v", typed, got, ok)
		}
	}
	for _, typed := range []string{"", "WDJB-MJH", "WDJB-MJHTT", "WDJA-MJHT", "WDJB-MJH1", "WDJB_MJHT", strings.Repeat(" ", 60) + "WDJBMJHT"} {
		if got, ok := ParseUserCode(typed); ok {
			t.Errorf("%q accepted as %q", typed, got)
		}
	}
}

func TestValidMowerName(t *testing.T) {
	for _, ok := range []string{"mower-01", "a", "7", strings.Repeat("a", 32)} {
		if !ValidMowerName(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", "-a", "a-", "Mower-01", "mower_01", "a.b", "a/b", "..", "a\n", "é", strings.Repeat("a", 33), "app", "events", "status"} {
		if ValidMowerName(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestCodesHideInLogs(t *testing.T) {
	for _, v := range []any{api.MowerCodeLookup{Code: "WDJB-MJHT"}, api.MowerCodeApproval{Code: "WDJB-MJHT", Name: "mower-01"}} {
		if s := fmt.Sprintf("%v %+v %#v", v, v, v); strings.Contains(s, "WDJB") {
			t.Error(s)
		}
	}
}
