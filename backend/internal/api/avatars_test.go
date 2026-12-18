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
