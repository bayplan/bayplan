package backup

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bayplan/bayplan/internal/settings"
)

func TestLibpqEnv(t *testing.T) {
	env, err := LibpqEnv("postgres://bayplan:s3cr%40t@db.internal:5433/bayplan?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PGHOST=db.internal", "PGPORT=5433", "PGUSER=bayplan", "PGDATABASE=bayplan", "PGPASSWORD=s3cr@t", "PGSSLMODE=require"} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %s in %v", want, env)
		}
	}

	// The embedded database: Unix socket, no password.
	env, err = LibpqEnv("postgres://bayplan@/bayplan?host=/tmp/bayplan-pg&sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(env, "PGHOST=/tmp/bayplan-pg") || slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, "PGPASSWORD=") }) {
		t.Fatalf("socket URL: %v", env)
	}

	env, err = LibpqEnv("host=db user=u password=p dbname=d sslmode=verify-full")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(env, "PGSSLMODE=verify-full") {
		t.Fatalf("key=value DSN: %v", env)
	}
}

// TestLibpqEnvTLSParams covers a DATABASE_URL with a private CA and a client
// certificate: pg_dump must get them too, or it cannot connect (or connects
// without verifying) where the server does.
func TestLibpqEnvTLSParams(t *testing.T) {
	for _, p := range libpqParams {
		t.Setenv(p.env, "")
	}
	t.Setenv("PGAPPNAME", "from-env")
	// pgconn opens the certificate files while parsing: they must exist.
	dir := filepath.Join(t.TempDir(), "my certs")
	ca, cert, key := writeTestCert(t, dir)
	env, err := LibpqEnv("postgres://u:p@db:5432/d?sslmode=verify-full&sslrootcert=" + url.PathEscape(ca) + "&sslcert=" + url.PathEscape(cert) + "&sslkey=" + url.PathEscape(key) + "&connect_timeout=7&options=-c%20statement_timeout%3D0")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PGSSLMODE=verify-full", "PGSSLROOTCERT=" + ca, "PGSSLCERT=" + cert, "PGSSLKEY=" + key, "PGCONNECT_TIMEOUT=7", "PGOPTIONS=-c statement_timeout=0", "PGAPPNAME=from-env"} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %s in the URL form", want)
		}
	}

	env, err = LibpqEnv(`host=db user=u password=p dbname=d sslmode=verify-ca sslrootcert='` + ca + `' application_name=it\'s`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PGSSLMODE=verify-ca", "PGSSLROOTCERT=" + ca, "PGAPPNAME=it's"} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %s in the keyword/value form", want)
		}
	}
}

// writeTestCert writes a self-signed certificate (used as CA and as client
// certificate) and its key into dir.
func writeTestCert(t *testing.T, dir string) (ca, cert, key string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test"}, NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ca, cert, key = filepath.Join(dir, "ca.crt"), filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	for path, data := range map[string][]byte{ca: certPEM, cert: certPEM, key: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return ca, cert, key
}

func TestServerBackupDue(t *testing.T) {
	now := time.Date(2026, 10, 18, 12, 0, 0, 0, time.UTC)
	c := settings.ServerBackup{Enabled: true, TargetID: 1, IntervalHours: 24, Keep: 7}
	if !Due(c, nil, now) {
		t.Fatal("never run: due")
	}
	last := now.Add(-23 * time.Hour)
	if Due(c, &last, now) {
		t.Fatal("23 h ago with a 24 h interval: not due")
	}
	last = now.Add(-24 * time.Hour)
	if !Due(c, &last, now) {
		t.Fatal("exactly one interval ago: due")
	}
	c.Enabled = false
	if Due(c, nil, now) {
		t.Fatal("disabled: never due")
	}
}

func TestValidateServerBackupSchedule(t *testing.T) {
	if err := ValidateSchedule(&settings.ServerBackup{}); err != nil {
		t.Fatalf("disabled needs nothing else: %v", err)
	}
	for _, c := range []settings.ServerBackup{
		{Enabled: true, IntervalHours: 24, Keep: 7},
		{Enabled: true, TargetID: 1, IntervalHours: 0, Keep: 7},
		{Enabled: true, TargetID: 1, IntervalHours: 24, Keep: 0},
	} {
		if err := ValidateSchedule(&c); err == nil {
			t.Errorf("%+v must be rejected", c)
		}
	}
}

// The server dumps share the bucket (and maybe the prefix) with the cluster
// backups: their retention must only ever touch .dump objects.
func TestServerDumpUploadAndRetention(t *testing.T) {
	target, f := newFakeTarget(t)
	ctx := context.Background()
	folder := target.key(ServerBackupFolder)
	if err := upload(ctx, target, folder+"/20260101T000000Z.tar.gz", []byte("cluster backup")); err != nil {
		t.Fatal(err)
	}
	for i, ts := range []string{"20260101T000000Z-1", "20260102T000000Z-2", "20260103T000000Z-3"} {
		data := []byte{byte(i), 'P', 'G'}
		if err := uploadFile(ctx, target, folder+"/"+ts+".dump", bytes.NewReader(data), int64(len(data))); err != nil {
			t.Fatal(err)
		}
	}
	deleted, err := pruneSuffix(ctx, target, folder, ".dump", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || !strings.HasSuffix(deleted[0], "20260101T000000Z-1.dump") {
		t.Fatalf("retention must delete only the oldest dump: %v", deleted)
	}
	if _, ok := f.objects[folder+"/20260101T000000Z.tar.gz"]; !ok {
		t.Fatal("the dump retention deleted a cluster backup")
	}
	got, err := download(ctx, target, folder+"/20260103T000000Z-3.dump")
	if err != nil || !bytes.Equal(got, []byte{2, 'P', 'G'}) {
		t.Fatalf("download: %v %v", got, err)
	}
}
