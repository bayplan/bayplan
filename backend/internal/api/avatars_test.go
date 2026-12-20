package api

import "testing"

func TestIdpPictureURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://lh3.googleusercontent.com/a/x=s96-c": "https://lh3.googleusercontent.com/a/x=s96-c",
		"http://example.com/p.png":                    "",
		"javascript:alert(1)":                         "",
		"data:image/png;base64,AAAA":                  "",
		"https://user:pw@example.com/p.png":           "",
		"":                                            "",
	} {
		if got := idpPictureURL(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
	long := "https://example.com/" + string(make([]byte, 3000))
	if idpPictureURL(long) != "" {
		t.Error("over-long URL kept")
	}
}

func TestPublicOnly(t *testing.T) {
	for addr, ok := range map[string]bool{
		"8.8.8.8:443":           true,
		"[2606:4700::1111]:443": true,
		"127.0.0.1:443":         false,
		"10.1.2.3:443":          false,
		"192.168.1.10:443":      false,
		"169.254.169.254:443":   false,
		"100.64.0.1:443":        false,
		"[::1]:443":             false,
		"[fd00::1]:443":         false,
		"0.0.0.0:443":           false,
	} {
		if err := publicOnly(nil, "tcp", addr, nil); (err == nil) != ok {
			t.Errorf("%s: err = %v", addr, err)
		}
	}
}
