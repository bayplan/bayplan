package api

import (
	"testing"

	"github.com/bayplan/bayplan/internal/backup"
	"github.com/bayplan/bayplan/internal/notify"
	"github.com/bayplan/bayplan/internal/settings"
)

// A save keeps a blank secret as the stored one; it must not move it to
// another destination (the test routes already refused this).
func TestStoredSecretNotMovedOnSave(t *testing.T) {
	saved := &notify.Channel{
		Config: notify.ChannelConfig{HeaderName: "Authorization"},
		Secret: notify.ChannelSecret{URL: "https://hooks.example/a", HeaderValue: "Bearer x"},
	}
	cases := map[string]struct {
		in   channelInput
		want string
	}{
		"same destination":    {channelInput{Config: &notify.ChannelConfig{HeaderName: "Authorization"}}, ""},
		"new URL keeps token": {channelInput{Secret: &notify.ChannelSecret{URL: "https://attacker.example"}}, "URL"},
		"new URL new token":   {channelInput{Secret: &notify.ChannelSecret{URL: "https://other.example", HeaderValue: "Bearer y"}}, ""},
		"TLS checks off":      {channelInput{Config: &notify.ChannelConfig{HeaderName: "Authorization", InsecureSkipVerify: true}}, "TLS settings"},
		"other header name":   {channelInput{Config: &notify.ChannelConfig{HeaderName: "X-Leak"}}, "header"},
	}
	for name, c := range cases {
		if got := channelSecretElsewhere(saved, c.in); got != c.want {
			t.Errorf("channel %s: got %q, want %q", name, got, c.want)
		}
	}

	cur := settings.SMTP{Host: "smtp.example", StartTLS: true}
	if smtpPasswordElsewhere(cur, cur) {
		t.Error("smtp: same server refused")
	}
	other := cur
	other.Host = "attacker.example"
	if !smtpPasswordElsewhere(other, cur) {
		t.Error("smtp: another host allowed")
	}

	st := &backup.Target{Endpoint: "https://s3.example", Region: "eu", SecretAccessKey: "k"}
	moved := *st
	moved.Endpoint = "https://attacker.example"
	if !targetSecretElsewhere(st, &moved, targetInput{}) {
		t.Error("backup: another endpoint allowed with the stored key")
	}
	key := "new"
	if targetSecretElsewhere(st, &moved, targetInput{SecretAccessKey: &key}) {
		t.Error("backup: a typed key refused")
	}
	same := *st
	if targetSecretElsewhere(st, &same, targetInput{}) {
		t.Error("backup: same endpoint refused")
	}
}
