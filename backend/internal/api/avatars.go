package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/avatar"
	"github.com/bayplan/bayplan/internal/middleware"
)

// Profile photos. Stored images are always avatar.Normalize output; see
// internal/avatar for why the server re-encodes them.

// avatarSQL is the photo URL of a user, always Bayplan's own endpoint: the
// browser never loads an image from a third party. Used by /me and /users.
const avatarSQL = `COALESCE('/api/users/' || u.id || '/avatar?v=' || a.etag, '')`

// avatarSourceSQL is where the photo came from: upload, directory or "".
const avatarSourceSQL = `COALESCE(a.source, '')`

func readAvatarInfo(ctx context.Context, db *pgxpool.Pool, userID int64) (src, source string, err error) {
	err = db.QueryRow(ctx,
		`SELECT `+avatarSQL+`, `+avatarSourceSQL+` FROM users u LEFT JOIN user_avatars a ON a.user_id = u.id WHERE u.id = $1`,
		userID).Scan(&src, &source)
	return src, source, err
}

// readImage takes the photo from a multipart field "file" or the raw body.
func readImage(w http.ResponseWriter, r *http.Request) ([]byte, error) {
	r.Body = http.MaxBytesReader(w, r.Body, avatar.MaxUpload+1<<16)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
		f, _, err := r.FormFile("file")
		if err != nil {
			return nil, err
		}
		defer f.Close()
		return io.ReadAll(io.LimitReader(f, avatar.MaxUpload+1))
	}
	return io.ReadAll(io.LimitReader(r.Body, avatar.MaxUpload+1))
}

// PutAvatar: PUT /api/auth/avatar. The user's own photo; it replaces a
// directory one and wins over the identity provider's.
func (h *AuthHandler) PutAvatar(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireCookieSession(w, r)
	if !ok {
		return
	}
	raw, err := readImage(w, r)
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		http.Error(w, "photo_too_large", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		http.Error(w, "the photo could not be read", http.StatusBadRequest)
		return
	}
	img, err := avatar.NormalizeContext(r.Context(), raw)
	switch {
	case errors.Is(err, avatar.ErrTooLarge):
		http.Error(w, "photo_too_large", http.StatusRequestEntityTooLarge)
		return
	case errors.Is(err, avatar.ErrUnsupported):
		http.Error(w, "photo_unsupported", http.StatusUnsupportedMediaType)
		return
	case err != nil:
		h.Logger.Error("avatar: normalize failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	if err := storeAvatar(r.Context(), h.DB, sess.UserID, "upload", img); err != nil {
		h.Logger.Error("avatar: store failed", "error", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "profile.avatar_updated", Result: audit.ResultSuccess})
	resp, err := h.currentUserResponse(r, sess.UserID, sess.Username, sess.MustChangePassword)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// DeleteAvatar: DELETE /api/auth/avatar. Removes the uploaded photo; the
// directory's or the provider's shows again at the next sign-in, if any.
func (h *AuthHandler) DeleteAvatar(w http.ResponseWriter, r *http.Request) {
	sess, ok := h.requireCookieSession(w, r)
	if !ok {
		return
	}
	if _, err := h.DB.Exec(r.Context(), `DELETE FROM user_avatars WHERE user_id = $1 AND source = 'upload'`, sess.UserID); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	audit.Log(r.Context(), h.DB, h.Logger, audit.Entry{UserID: &sess.UserID, IP: middleware.ClientIP(r), Action: "profile.avatar_removed", Result: audit.ResultSuccess})
	resp, err := h.currentUserResponse(r, sess.UserID, sess.Username, sess.MustChangePassword)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func storeAvatar(ctx context.Context, db *pgxpool.Pool, userID int64, source string, img []byte) error {
	_, err := db.Exec(ctx,
		`INSERT INTO user_avatars (user_id, source, image, etag) VALUES ($1, $2, $3, $4)
		 ON CONFLICT (user_id) DO UPDATE SET source = EXCLUDED.source, image = EXCLUDED.image, etag = EXCLUDED.etag, updated_at = now()`,
		userID, source, img, avatar.ETag(img))
	return err
}

// syncDirectoryAvatar keeps a directory user's photo in step with the
// directory at each sign-in: replaced when it changed, removed when it is
// gone, never touching one the user uploaded.
func syncDirectoryAvatar(ctx context.Context, db *pgxpool.Pool, userID int64, raw []byte, origin string) error {
	if len(raw) == 0 {
		_, err := db.Exec(ctx, `DELETE FROM user_avatars WHERE user_id = $1 AND source = 'directory'`, userID)
		return err
	}
	img, err := avatar.NormalizeContext(ctx, raw)
	if err != nil {
		return fmt.Errorf("directory photo: %w", err)
	}
	_, err = db.Exec(ctx,
		`INSERT INTO user_avatars (user_id, source, image, etag, origin) VALUES ($1, 'directory', $2, $3, NULLIF($4, ''))
		 ON CONFLICT (user_id) DO UPDATE SET image = EXCLUDED.image, etag = EXCLUDED.etag, origin = EXCLUDED.origin, updated_at = now()
		 WHERE user_avatars.source = 'directory' AND (user_avatars.etag <> EXCLUDED.etag OR user_avatars.origin IS DISTINCT FROM EXCLUDED.origin)`,
		userID, img, avatar.ETag(img), origin)
	return err
}

// syncIdPPicture brings an OIDC user's "picture" into Bayplan. The server
// fetches it (once per URL) and stores it re-encoded, instead of handing the
// URL to browsers: whoever can set their picture at the identity provider
// could otherwise make every admin's browser load a resource of their choice
// (tracking who looks at the users page, and when). The fetch is locked down
// against SSRF: https only, public addresses only (checked on the resolved IP
// at connect time), a few redirects, a short timeout and a size cap.
func syncIdPPicture(ctx context.Context, db *pgxpool.Pool, logger *slog.Logger, userID int64, picture string) {
	pic := idpPictureURL(picture)
	if pic == "" {
		if _, err := db.Exec(ctx, `DELETE FROM user_avatars WHERE user_id = $1 AND source = 'directory'`, userID); err != nil {
			logger.Warn("login: removing the provider photo failed", "error", err)
		}
		return
	}
	var same bool
	_ = db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM user_avatars WHERE user_id = $1 AND (source = 'upload' OR origin = $2))`, userID, pic).Scan(&same)
	if same {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	raw, err := fetchPublicImage(ctx, pic)
	if err == nil {
		err = syncDirectoryAvatar(ctx, db, userID, raw, pic)
	}
	if err != nil {
		logger.Warn("login: provider photo ignored", "user", userID, "error", err)
	}
}

var errNotPublic = errors.New("the photo URL does not point to a public address")

// publicOnly refuses, at connect time and on the resolved address, anything
// that is not a public unicast IP: loopback, private ranges, link-local
// (cloud metadata), CGNAT, multicast and unspecified.
func publicOnly(_ context.Context, _, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return err
	}
	ip := net.ParseIP(host)
	if ip == nil || !isPublicIP(ip) {
		return errNotPublic
	}
	// IPv6 forms that carry an IPv4 address (NAT64, 6to4, Teredo) reach that
	// IPv4 through a gateway: the embedded address must be public too.
	if v4 := embeddedIPv4(ip); v4 != nil && !isPublicIP(v4) {
		return errNotPublic
	}
	return nil
}

func isPublicIP(ip net.IP) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, n := range specialUse {
		if n.Contains(ip) {
			return false
		}
	}
	return true
}

// specialUse: ranges IsGlobalUnicast accepts that are not the public
// Internet (RFC 6890 and friends), so the picture fetch cannot reach them.
var specialUse = []*net.IPNet{
	mustCIDR("0.0.0.0/8"),       // "this network"
	mustCIDR("100.64.0.0/10"),   // carrier-grade NAT
	mustCIDR("192.0.0.0/24"),    // IETF protocol assignments
	mustCIDR("192.0.2.0/24"),    // documentation
	mustCIDR("198.18.0.0/15"),   // benchmarking
	mustCIDR("198.51.100.0/24"), // documentation
	mustCIDR("203.0.113.0/24"),  // documentation
	mustCIDR("240.0.0.0/4"),     // reserved
	mustCIDR("fec0::/10"),       // deprecated site-local
	mustCIDR("2001:db8::/32"),   // documentation
	mustCIDR("100::/64"),        // discard-only
}

var (
	nat64     = mustCIDR("64:ff9b::/96")
	nat64Loc  = mustCIDR("64:ff9b:1::/48")
	sixToFour = mustCIDR("2002::/16")
	teredo    = mustCIDR("2001::/32")
)

func mustCIDR(s string) *net.IPNet {
	_, n, err := net.ParseCIDR(s)
	if err != nil {
		panic(err)
	}
	return n
}

// embeddedIPv4 returns the IPv4 address an IPv6 transition address carries,
// or nil. A NAT64 address embeds it in its last 32 bits (the local-use
// prefix is treated alike), 6to4 in bits 16-47, Teredo (the client side)
// inverted in its last 32 bits.
func embeddedIPv4(ip net.IP) net.IP {
	if ip.To4() != nil {
		return nil
	}
	ip = ip.To16()
	switch {
	case nat64.Contains(ip), nat64Loc.Contains(ip):
		return net.IPv4(ip[12], ip[13], ip[14], ip[15])
	case sixToFour.Contains(ip):
		return net.IPv4(ip[2], ip[3], ip[4], ip[5])
	case teredo.Contains(ip):
		return net.IPv4(^ip[12], ^ip[13], ^ip[14], ^ip[15])
	}
	return nil
}

var pictureClient = &http.Client{
	Timeout: 10 * time.Second,
	Transport: &http.Transport{
		// No proxy: the dial check below must see the real destination.
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second, ControlContext: publicOnly}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		MaxIdleConns:        2,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || req.URL.Scheme != "https" {
			return errors.New("photo redirect refused")
		}
		return nil
	},
}

func fetchPublicImage(ctx context.Context, raw string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "image/png,image/jpeg,image/webp,image/gif")
	resp, err := pictureClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("photo URL answered %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, avatar.MaxUpload+1))
	if err != nil {
		return nil, err
	}
	if len(body) > avatar.MaxUpload {
		return nil, avatar.ErrTooLarge
	}
	return body, nil
}

// idpPictureURL keeps the OIDC picture only when it is a plain https URL of
// sane length, before the server fetches it.
func idpPictureURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return ""
	}
	return u.String()
}

// GetAvatar: GET /api/users/{id}/avatar. Any signed-in user may see the
// photos (the panel shows who did what). Served with headers that keep the
// browser from treating it as anything but a PNG.
func GetAvatar(db *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
		if err != nil {
			http.Error(w, "invalid id", http.StatusBadRequest)
			return
		}
		var (
			img  []byte
			etag string
		)
		err = db.QueryRow(r.Context(), `SELECT image, etag FROM user_avatars WHERE user_id = $1`, id).Scan(&img, &etag)
		if errors.Is(err, pgx.ErrNoRows) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		h := w.Header()
		h.Set("ETag", `"`+etag+`"`)
		h.Set("Cache-Control", "private, max-age=86400")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
		if r.Header.Get("If-None-Match") == `"`+etag+`"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		h.Set("Content-Type", "image/png")
		h.Set("Content-Length", strconv.Itoa(len(img)))
		_, _ = w.Write(img)
	}
}

// RemoveAvatar: DELETE /api/users/{id}/avatar. An admin takes down any photo.
// One from the directory or the provider comes back at the user's next
// sign-in if it is still there: the lasting fix is in the source, or turning
// the LDAP photo attribute off.
func (h *UsersHandler) RemoveAvatar(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	var username string
	if err := h.DB.QueryRow(r.Context(), `SELECT username FROM users WHERE id = $1`, id).Scan(&username); err != nil {
		http.Error(w, "user not found", http.StatusNotFound)
		return
	}
	if _, err := h.DB.Exec(r.Context(), `DELETE FROM user_avatars WHERE user_id = $1`, id); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.auditUser(r, "user.avatar_removed", audit.ResultSuccess, id, username, nil)
	w.WriteHeader(http.StatusNoContent)
}
