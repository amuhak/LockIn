package auth

import (
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/amuhak/lockin/internal/db"
)

func FuzzDeviceCookie(f *testing.F) {
	d, err := db.Open(":memory:")
	if err != nil {
		f.Fatalf("db.Open: %v", err)
	}
	f.Cleanup(func() { _ = d.Close() })

	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		f.Fatalf("rand.Read: %v", err)
	}
	mgr, err := NewManagerWithSecret(d, secret)
	if err != nil {
		f.Fatalf("NewManagerWithSecret: %v", err)
	}

	user, err := d.CreateUser("FuzzUser", false)
	if err != nil {
		f.Fatalf("CreateUser: %v", err)
	}

	rec := httptest.NewRecorder()
	issueReq := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
	if err := mgr.IssueDeviceCookie(rec, issueReq, user.ID, 24*time.Hour); err != nil {
		f.Fatalf("IssueDeviceCookie: %v", err)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 {
		f.Fatalf("expected 1 issued cookie, got %d", len(cookies))
	}
	validCookie := cookies[0].Value
	raw, sig, _ := strings.Cut(validCookie, ".")

	seeds := []string{
		validCookie,
		"",
		".",
		raw,
		"." + sig,
		raw + ".",
		raw[:len(raw)/2] + "." + sig,
		raw + "." + sig[:len(sig)/2],
		"X" + raw[1:] + "." + sig,
		raw + ".X" + sig[1:],
		validCookie + ".extra",
		"\x00\xff\xfe\xfd",
		strings.Repeat("A", 512) + "." + strings.Repeat("B", 512),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	f.Fuzz(func(t *testing.T, val string) {
		req := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
		req.AddCookie(&http.Cookie{Name: DeviceCookieName, Value: val})

		// Determine what cookie value net/http actually preserves after AddCookie serialization,
		// since AddCookie strips invalid cookie bytes (e.g. ';', '"', control chars).
		parsed, cookieErr := req.Cookie(DeviceCookieName)
		deliveredValid := cookieErr == nil && parsed.Value == validCookie

		gotUser, _, authErr := mgr.AuthenticateRequest(req)
		if !deliveredValid && gotUser != nil && authErr == nil {
			t.Fatalf("AuthenticateRequest succeeded for non-valid cookie input %q (delivered %q)", val, func() string {
				if parsed != nil {
					return parsed.Value
				}
				return ""
			}())
		}
		if deliveredValid && (authErr != nil || gotUser == nil || gotUser.ID != user.ID) {
			t.Fatalf("AuthenticateRequest failed for valid cookie: user=%+v err=%v", gotUser, authErr)
		}
	})
}
