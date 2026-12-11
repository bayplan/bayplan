package api

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/bayplan/bayplan/internal/audit"
	"github.com/bayplan/bayplan/internal/middleware"
)

// Connection tests ("Test connection" in every form that talks to an external
// service: SMTP, notification channels, S3 targets, registries, cloud
// credentials, Helm repos, GitOps sources, OIDC). They all share one contract
// (see "Connection tests" in docs/ARCHITECTURE.md):
//
//   - they test the values of the FORM, not only what is saved, so a typo is
//     caught before saving; a blank secret together with the id of a saved
//     item means "use the stored one", the same rule as the edit routes;
//   - a failure of the remote service is the RESULT, not an HTTP error: 200
//     with ok=false and the service's own message. 400 only when the form is
//     invalid, with the same validation as create/update;
//   - they have no side effects on the remote side beyond what is needed to
//     prove access (no bucket created, nothing applied to a cluster);
//   - every run is audited as <integration>.test, success or failure, with
//     the destination and never a secret.

// connTestResult is the body of every connection test.
type connTestResult struct {
	OK        bool           `json:"ok"`
	LatencyMs int64          `json:"latencyMs"`
	Message   string         `json:"message,omitempty"`
	Error     string         `json:"error,omitempty"`
	Detail    map[string]any `json:"detail,omitempty"`
}

// connTestFunc runs one test. message and detail describe a success
// ("connected as …"); the error, already redacted by the caller, a failure.
type connTestFunc func(ctx context.Context) (message string, detail map[string]any, err error)

// runConnTest runs fn with its own timeout and measures it. now is injected so
// the latency is testable.
func runConnTest(ctx context.Context, timeout time.Duration, now func() time.Time, fn connTestFunc) connTestResult {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := now()
	msg, detail, err := fn(ctx)
	res := connTestResult{LatencyMs: now().Sub(start).Milliseconds(), Message: msg, Detail: detail}
	if err != nil {
		res.Error = err.Error()
		// "context deadline exceeded" / "i/o timeout" say nothing to an admin;
		// the usual cause is a wrong host or port, or a firewall dropping the
		// packets. The duration is not quoted: the inner client may have
		// given up before this test's own timeout.
		if isTimeout(err) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.Error = "no answer from the server (wrong host or port, or a firewall dropping the connection): " + res.Error
		}
		res.Message, res.Detail = "", nil
		return res
	}
	res.OK = true
	return res
}

// respondConnTest runs the test, audits it and answers. target names the
// destination for the audit (host, URL without credentials, bucket…).
func respondConnTest(w http.ResponseWriter, r *http.Request, db *pgxpool.Pool, logger *slog.Logger, action string, target map[string]any, timeout time.Duration, fn connTestFunc) {
	res := runConnTest(r.Context(), timeout, time.Now, fn)
	entry := audit.Entry{IP: middleware.ClientIP(r), Action: action, Result: audit.ResultSuccess, Detail: map[string]any{}}
	for k, v := range target {
		entry.Detail[k] = v
	}
	entry.Detail["latencyMs"] = res.LatencyMs
	if !res.OK {
		entry.Result = audit.ResultFailure
		entry.Detail["error"] = res.Error
	}
	if sess, ok := middleware.SessionFromContext(r.Context()); ok {
		entry.UserID = &sess.UserID
		entry.ActorUsername = sess.Username
	}
	audit.Log(context.WithoutCancel(r.Context()), db, logger, entry)
	writeJSON(w, http.StatusOK, res)
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// storedSecretElsewhere is the 400 of a test or a save that would send a
// stored secret to a destination other than the one it was saved for. A blank
// secret in the form means "the stored one", and that is only safe against the
// saved destination: otherwise a test (which saves nothing and only leaves a
// *.test audit row), or a save followed by a test or a delivery, would hand a
// write-only secret to any host typed in the form.
func storedSecretElsewhere(w http.ResponseWriter, what string) {
	http.Error(w, "the stored secret is only reused against the saved "+what+"; type it again to use another one", http.StatusBadRequest)
}
