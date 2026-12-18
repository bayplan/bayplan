package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/avatar"
	"github.com/bayplan/bayplan/internal/middleware"
)

// Profile photos. Stored images are always avatar.Normalize output; see
// internal/avatar for why the server re-encodes them.

// avatarSQL resolves the photo of a user: the stored image (upload or
// directory) wins over the OIDC picture URL. Used by /me and /users.
const avatarSQL = `COALESCE('/api/users/' || u.id || '/avatar?v=' || a.etag, u.avatar_url, '')`

// avatarSourceSQL is where the photo came from: upload, directory, idp or "".
const avatarSourceSQL = `COALESCE(a.source, CASE WHEN u.avatar_url IS NOT NULL THEN 'idp' END, '')`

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
	if err != nil {
		http.Error(w, "the photo could not be read", http.StatusBadRequest)
		return
	}
	img, err := avatar.Normalize(raw)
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
func syncDirectoryAvatar(ctx context.Context, db *pgxpool.Pool, userID int64, raw []byte) error {
	if len(raw) == 0 {
		_, err := db.Exec(ctx, `DELETE FROM user_avatars WHERE user_id = $1 AND source = 'directory'`, userID)
		return err
	}
	img, err := avatar.Normalize(raw)
	if err != nil {
		return fmt.Errorf("directory photo: %w", err)
	}
	_, err = db.Exec(ctx,
		`INSERT INTO user_avatars (user_id, source, image, etag) VALUES ($1, 'directory', $2, $3)
		 ON CONFLICT (user_id) DO UPDATE SET image = EXCLUDED.image, etag = EXCLUDED.etag, updated_at = now()
		 WHERE user_avatars.source = 'directory' AND user_avatars.etag <> EXCLUDED.etag`,
		userID, img, avatar.ETag(img))
	return err
}

// idpPictureURL keeps the OIDC picture only when it is a plain https URL of
// sane length: the browser loads it, so it must not be a javascript: or data:
// URL or a megabyte of text.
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

// RemoveAvatar: DELETE /api/users/{id}/avatar. An admin takes down an
// uploaded photo (a directory one would come back at the next sign-in, so
// that is fixed in the directory).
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
	if _, err := h.DB.Exec(r.Context(), `DELETE FROM user_avatars WHERE user_id = $1 AND source = 'upload'`, id); err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h.auditUser(r, "user.avatar_removed", audit.ResultSuccess, id, username, nil)
	w.WriteHeader(http.StatusNoContent)
}
