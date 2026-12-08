package arlo

import (
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func TestLogin(t *testing.T) {
	fake := newFakeArlo(t)
	srv := httptest.NewServer(fake)
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "session.json")

	codes := 0
	login := func() error {
		cfg := Config{
			Email: "me@example.com", Password: "secret", SessionPath: path,
			Code: func(context.Context, time.Time) (string, error) { codes++; return "123456", nil },
		}
		acc, err := newAPI(cfg, srv.URL, srv.URL).login(t.Context())
		if err != nil {
			return err
		}
		if acc.url != fakeMQTTURL || acc.userID != "U1" || acc.token != fake.issued || acc.expires.Before(time.Now()) {
			t.Errorf("access %+v", acc)
		}
		return nil
	}
	expect := func(step string, want ...string) {
		t.Helper()
		if got := fake.takeCalls(); !slices.Equal(got, want) {
			t.Errorf("%s:\n got %v\nwant %v", step, got, want)
		}
	}

	// First run: email 2FA, then pairing.
	if err := login(); err != nil {
		t.Fatal(err)
	}
	expect("first login",
		"OPTIONS /api/auth", "/api/auth", "OPTIONS /api/getFactorId", "/api/getFactorId", "/api/getFactors",
		"OPTIONS /api/startAuth", "/api/startAuth", "/api/finishAuth", "/api/validateAccessToken", "/api/startPairingFactor",
		"/hmsweb/users/session/v3")
	if codes != 1 {
		t.Errorf("code asked %d times", codes)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("session file: %v %v", info, err)
	}

	// Second run: the saved token is still valid, no auth at all.
	if err := login(); err != nil {
		t.Fatal(err)
	}
	expect("token reuse", "/api/validateAccessToken", "/hmsweb/users/session/v3")

	// Token expired, twice: one auth each, trusted browser, no code. The
	// second only passes if the rotated trust cookie was saved.
	for range 2 {
		fake.issued = "expired"
		if err := login(); err != nil {
			t.Fatal(err)
		}
		expect("trusted browser",
			"/api/validateAccessToken", "OPTIONS /api/auth", "/api/auth", "OPTIONS /api/getFactorId", "/api/getFactorId",
			"OPTIONS /api/startAuth", "/api/startAuth",
			"/api/validateAccessToken", "/hmsweb/users/session/v3")
	}
	if codes != 1 {
		t.Errorf("code asked %d times", codes)
	}

	// The trust check failing for another reason than an untrusted browser:
	// no email 2FA, and the trust cookie stays good for the next login.
	fake.issued, fake.mfaDown = "expired", true
	if err := login(); err == nil {
		t.Fatal("login succeeded with the trust check down")
	}
	expect("trust check down", "/api/validateAccessToken", "OPTIONS /api/auth", "/api/auth", "OPTIONS /api/getFactorId", "/api/getFactorId")
	fake.mfaDown = false
	if err := login(); err != nil {
		t.Fatal(err)
	}
	expect("trust check back",
		"/api/validateAccessToken", "OPTIONS /api/auth", "/api/auth", "OPTIONS /api/getFactorId", "/api/getFactorId",
		"OPTIONS /api/startAuth", "/api/startAuth",
		"/api/validateAccessToken", "/hmsweb/users/session/v3")
	if codes != 1 {
		t.Errorf("code asked %d times", codes)
	}

	// Arlo down: a 5xx is no refusal. A saved token Arlo cannot check is
	// kept, with no auth attempt.
	fake.down = "/api/validateAccessToken"
	if err := login(); err == nil || errors.Is(err, errAuthRefused) {
		t.Fatalf("validate down: %v", err)
	}
	expect("validate down", "/api/validateAccessToken")
	fake.issued, fake.down = "expired", "/api/auth"
	if err := login(); err == nil || errors.Is(err, errAuthRefused) {
		t.Fatalf("auth down: %v", err)
	}
	expect("auth down", "/api/validateAccessToken", "OPTIONS /api/auth", "/api/auth")
	fake.down = ""

	// Refused auth: exactly one attempt, then an error.
	fake.issued, fake.refuse = "expired", true
	if err := login(); !errors.Is(err, errAuthRefused) {
		t.Fatalf("refused: %v", err)
	}
	expect("refused", "/api/validateAccessToken", "OPTIONS /api/auth", "/api/auth")
}

func TestCodeFromMail(t *testing.T) {
	raw := "From: Arlo <do_not_reply@arlo.com>\r\n" +
		"Subject: Your one-time authentication code\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: multipart/alternative; boundary=b\r\n\r\n" +
		"--b\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: quoted-printable\r\n\r\n" +
		"Your code expires in 15 minutes. Account 555123.\r\n\r\n   482913=20\r\n\r\n" +
		"--b\r\nContent-Type: text/html\r\n\r\n<p>482913</p>\r\n--b--\r\n"
	if got := codeFromMail([]byte(raw)); got != "482913" {
		t.Errorf("code %q", got)
	}
	if got := codeFromMail([]byte("Subject: hi\r\n\r\nno code here 123\r\n")); got != "" {
		t.Errorf("code %q", got)
	}
}
