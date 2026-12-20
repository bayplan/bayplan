package api

import (
	"net"
	"testing"
	"time"
)

func TestLDAPDecision(t *testing.T) {
	now := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	ago := func(d time.Duration) *time.Time { t := now.Add(-d); return &t }
	cases := map[string]struct {
		checked          *time.Time
		failedAt, denied time.Time
		want             ldapStep
	}{
		"fresh":                         {checked: ago(5 * time.Minute), want: ldapAllow},
		"due":                           {checked: ago(20 * time.Minute), want: ldapRecheckN},
		"never checked":                 {want: ldapRecheckN},
		"outage, within backoff":        {checked: ago(2 * time.Hour), failedAt: *ago(5 * time.Minute), want: ldapAllow},
		"outage, backoff over":          {checked: ago(2 * time.Hour), failedAt: *ago(20 * time.Minute), want: ldapRecheckN},
		"outage beyond grace":           {checked: ago(25 * time.Hour), failedAt: *ago(5 * time.Minute), want: ldapRecheckN},
		"refused recently":              {checked: ago(2 * time.Hour), denied: *ago(5 * time.Minute), want: ldapDeny},
		"refused, never checked":        {denied: *ago(5 * time.Minute), want: ldapDeny},
		"refused long ago":              {checked: ago(2 * time.Hour), denied: *ago(20 * time.Minute), want: ldapRecheckN},
		"signed in again after refusal": {checked: ago(1 * time.Minute), denied: *ago(5 * time.Minute), want: ldapAllow},
	}
	for name, c := range cases {
		if got := ldapDecision(now, c.checked, c.failedAt, c.denied); got != c.want {
			t.Errorf("%s: got %d, want %d", name, got, c.want)
		}
	}
}

func TestIsPublicIPSpecialUse(t *testing.T) {
	for _, s := range []string{"0.1.2.3", "192.0.0.8", "198.18.0.1", "198.19.255.1", "240.0.0.1", "100.64.0.1", "fec0::1", "2001:db8::1", "10.0.0.1", "127.0.0.1", "169.254.169.254", "::1"} {
		if isPublicIP(net.ParseIP(s)) {
			t.Errorf("%s accepted as public", s)
		}
	}
	for _, s := range []string{"8.8.8.8", "1.1.1.1", "2606:4700::1111"} {
		if !isPublicIP(net.ParseIP(s)) {
			t.Errorf("%s refused", s)
		}
	}
}
