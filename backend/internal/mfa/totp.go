// Package mfa is the second sign-in factor for users who sign in with a
// password (local and LDAP): time-based one-time codes (TOTP, RFC 6238) from
// any authenticator app, plus single-use recovery codes. OIDC users never
// get here: their identity provider owns their second factor.
package mfa

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238 default; what every authenticator app implements
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"

	"rsc.io/qr"
)

const (
	// Period and Digits are the RFC 6238 defaults. Authenticator apps
	// ignore other values more often than not, so they are not configurable.
	Period = 30 * time.Second
	Digits = 6
	// skew accepts the code of the previous and the next period: phone
	// clocks drift, and a code typed at :29 arrives at :31.
	skew = 1
	// secretBytes is the 160-bit key RFC 4226 recommends for HMAC-SHA1.
	secretBytes = 20
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateSecret returns a new random TOTP key.
func GenerateSecret() ([]byte, error) {
	s := make([]byte, secretBytes)
	if _, err := rand.Read(s); err != nil {
		return nil, err
	}
	return s, nil
}

// EncodeSecret is the base32 form users type into an app by hand.
func EncodeSecret(secret []byte) string { return b32.EncodeToString(secret) }

// DecodeSecret parses EncodeSecret's output.
func DecodeSecret(s string) ([]byte, error) {
	return b32.DecodeString(strings.ToUpper(strings.TrimSpace(s)))
}

// Step is the TOTP counter for a moment.
func Step(t time.Time) int64 { return t.Unix() / int64(Period/time.Second) }

// Code computes the code for one step (RFC 4226 dynamic truncation).
func Code(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", Digits, bin%1_000_000)
}

// Verify checks code against the steps around now and returns the step it
// matched. A step at or before lastStep is refused: a code is valid once,
// so one read over a shoulder or from a phishing page cannot be replayed
// within its 90-second window. Every candidate is compared in constant time.
func Verify(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	code = normalizeCode(code)
	if len(code) != Digits {
		return 0, false
	}
	cur := Step(now)
	matched := int64(0)
	for s := cur - skew; s <= cur+skew; s++ {
		if subtle.ConstantTimeCompare([]byte(Code(secret, s)), []byte(code)) == 1 && s > lastStep {
			matched = s
		}
	}
	return matched, matched != 0
}

func normalizeCode(code string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' {
			return -1
		}
		return r
	}, strings.TrimSpace(code))
}

// OTPAuthURI is the otpauth:// URI authenticator apps read from the QR code.
// The issuer goes in the label and as a parameter, which is what keeps
// entries apart in apps that show either.
func OTPAuthURI(issuer, account string, secret []byte) string {
	label := url.PathEscape(issuer) + ":" + url.PathEscape(account)
	q := url.Values{}
	q.Set("secret", EncodeSecret(secret))
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(Digits))
	q.Set("period", fmt.Sprint(int(Period/time.Second)))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// QRDataURL renders uri as a PNG data URL. Rendered server-side so the
// secret never goes through a third-party script in the browser and the
// bundle does not grow a QR library.
func QRDataURL(uri string) (string, error) {
	c, err := qr.Encode(uri, qr.M)
	if err != nil {
		return "", err
	}
	c.Scale = 6
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(c.PNG()), nil
}

// RecoveryCodeCount is how many single-use codes a user gets.
const RecoveryCodeCount = 10

// recoveryAlphabet leaves out 0/1/8/9 and b/i/l/o so a code copied by hand
// off paper is not ambiguous: 28 symbols.
const recoveryAlphabet = "acdefghjkmnpqrstuvwxyz234567"

// GenerateRecoveryCodes returns RecoveryCodeCount codes like "k7m2-qx9f-tp4r"
// (12 symbols, ~57 bits each).
func GenerateRecoveryCodes() ([]string, error) {
	out := make([]string, 0, RecoveryCodeCount)
	for range RecoveryCodeCount {
		var b bytes.Buffer
		buf := make([]byte, 1)
		for n := 0; n < 12; {
			if _, err := rand.Read(buf); err != nil {
				return nil, err
			}
			// Rejection sampling: 256 is not a multiple of 28, and taking
			// the modulo of every byte would favour the first symbols.
			if int(buf[0]) >= 256-256%len(recoveryAlphabet) {
				continue
			}
			if n > 0 && n%4 == 0 {
				b.WriteByte('-')
			}
			b.WriteByte(recoveryAlphabet[int(buf[0])%len(recoveryAlphabet)])
			n++
		}
		out = append(out, b.String())
	}
	return out, nil
}

// HashRecoveryCode is how a recovery code is stored: case, spaces and dashes
// do not matter when it is typed back. A plain SHA-256 is enough, the codes
// are random with ~57 bits, not passwords that need a slow hash.
func HashRecoveryCode(code string) string {
	n := strings.ToLower(normalizeCode(code))
	sum := sha256.Sum256([]byte("bayplan-recovery-v1\x00" + n))
	return hex.EncodeToString(sum[:])
}

// LooksLikeRecoveryCode tells a recovery code from a TOTP code in the same
// input field.
func LooksLikeRecoveryCode(s string) bool {
	return len(normalizeCode(s)) > Digits
}
