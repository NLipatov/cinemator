package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"cinemator/config"

	"golang.org/x/crypto/bcrypt"
)

func TestSessionRenewalWindow(t *testing.T) {
	for _, test := range []struct {
		name      string
		remaining time.Duration
		renew     bool
	}{
		{"before window", sessionTTL/3 + time.Second, false},
		{"at window", sessionTTL / 3, true},
		{"inside window", time.Hour, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				_, handler := sessionServerForTest(t)
				cookie := signedSessionCookieForTest(time.Now().Add(test.remaining), "1")
				rec := serveRequest(handler, httptest.NewRequest(http.MethodGet, "/api/downloads", nil), cookie)
				if rec.Code != http.StatusOK {
					t.Fatalf("status = %d, want 200", rec.Code)
				}
				if !test.renew {
					if len(rec.Result().Cookies()) != 0 {
						t.Fatal("session renewed outside its renewal window")
					}
					return
				}
				renewed := responseSessionForTest(t, rec)
				assertSessionForTest(t, renewed, time.Now().Add(sessionTTL), 2)
				if renewed.Value == cookie.Value {
					t.Fatal("renewal reused the previous token")
				}
				if renewed.MaxAge != int(sessionTTL/time.Second) || !renewed.HttpOnly || !renewed.Secure || renewed.SameSite != http.SameSiteStrictMode {
					t.Fatal("renewed cookie lost its lifetime or security attributes")
				}
			})
		})
	}
}

func TestSessionRenewalLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, handler := sessionServerForTest(t)
		login := func() *http.Cookie {
			rec := serveRequest(handler, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":"correct horse"}`)), nil)
			cookie := responseSessionForTest(t, rec)
			assertSessionForTest(t, cookie, time.Now().Add(sessionTTL), 0)
			return cookie
		}
		request := func(cookie *http.Cookie) *httptest.ResponseRecorder {
			return serveRequest(handler, httptest.NewRequest(http.MethodGet, "/api/downloads", nil), cookie)
		}
		cookie := login()
		for count := 1; count <= maxSessionRenewals; count++ {
			time.Sleep(sessionTTL * 2 / 3)
			previous := cookie
			cookie = responseSessionForTest(t, request(previous))
			assertSessionForTest(t, cookie, time.Now().Add(sessionTTL), count)

			// A lost renewal response must not strand the previous, unexpired cookie.
			retried := responseSessionForTest(t, request(previous))
			assertSessionForTest(t, retried, cookie.Expires, count)
			if retried.Value == cookie.Value {
				t.Fatal("separate renewals reused the same token")
			}
			if rec := request(cookie); rec.Code != http.StatusOK || len(rec.Result().Cookies()) != 0 {
				t.Fatal("freshly renewed session was rejected or renewed again")
			}
		}
		time.Sleep(sessionTTL * 2 / 3)
		if rec := request(cookie); rec.Code != http.StatusOK || len(rec.Result().Cookies()) != 0 {
			t.Fatal("exhausted session must remain usable without further renewal")
		}
		time.Sleep(sessionTTL / 3)
		if rec := request(cookie); rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
			t.Fatal("expired session was accepted or renewed")
		}
		wrongPassword := serveRequest(handler, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":"wrong"}`)), cookie)
		if wrongPassword.Code != http.StatusUnauthorized || len(wrongPassword.Result().Cookies()) != 0 {
			t.Fatal("incorrect password reset the session")
		}
		cookie = login()
		if request(cookie).Code != http.StatusOK {
			t.Fatal("password login did not restore access")
		}
	})
}

func TestSessionRejectsInvalidTokens(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, handler := sessionServerForTest(t)
		expiresAt := time.Now().Add(time.Hour)
		tampered := signedSessionCookieForTest(expiresAt, "1")
		parts := strings.Split(tampered.Value, ".")
		expiryAndNonce := "." + parts[1] + "." + parts[2]
		invalidID := signedSessionPayloadForTest(strings.Join(parts[:4], ".") + ".short")
		parts[3] = "0"
		tampered.Value = strings.Join(parts, ".")
		for _, test := range []struct {
			name   string
			cookie *http.Cookie
		}{
			{"missing", nil},
			{"expired", signedSessionCookieForTest(time.Now().Add(-time.Second), "0")},
			{"at expiry", signedSessionCookieForTest(time.Now(), "0")},
			{"unexpired v1", signedSessionPayloadForTest("v1" + expiryAndNonce)},
			{"unexpired v2", signedSessionPayloadForTest("v2" + expiryAndNonce + ".1")},
			{"negative count", signedSessionCookieForTest(expiresAt, "-1")},
			{"excess count", signedSessionCookieForTest(expiresAt, strconv.Itoa(maxSessionRenewals+1))},
			{"missing count", signedSessionCookieForTest(expiresAt, "")},
			{"invalid count", signedSessionCookieForTest(expiresAt, "abc")},
			{"overflow count", signedSessionCookieForTest(expiresAt, "99999999999999999999999999999999")},
			{"unknown version", signedSessionPayloadForTest("v4" + expiryAndNonce + ".1." + parts[4])},
			{"invalid session ID", invalidID},
			{"tampered count", tampered},
		} {
			rec := serveRequest(handler, httptest.NewRequest(http.MethodGet, "/api/downloads", nil), test.cookie)
			if rec.Code != http.StatusUnauthorized || len(rec.Result().Cookies()) != 0 {
				t.Errorf("%s: status = %d with %d cookies, want 401 without cookies", test.name, rec.Code, len(rec.Result().Cookies()))
			}
		}
	})
}

func TestSessionLogoutDoesNotRenew(t *testing.T) {
	_, handler := sessionServerForTest(t)
	cookie := signedSessionCookieForTest(time.Now().Add(time.Hour), "0")
	rec := serveRequest(handler, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil), cookie)
	if responseSessionForTest(t, rec).MaxAge >= 0 {
		t.Fatal("logout did not remove the session cookie")
	}
}

func TestQRSessionInheritsRenewalBudget(t *testing.T) {
	for _, count := range []int{0, 1, maxSessionRenewals} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auth, handler := sessionServerForTest(t)
				expiresAt := time.Now().Add(time.Hour)
				parent := signedSessionCookieForTest(expiresAt, strconv.Itoa(count))
				for range 2 {
					deviceToken, request, err := auth.startSignInRequest("https://cinemator.test", time.Now())
					if err != nil {
						t.Fatal(err)
					}
					approvalPath := "/api/auth/sign-in-approvals/" + request.approvalToken
					approved := serveRequest(handler, httptest.NewRequest(http.MethodPost, approvalPath, nil), parent)
					if approved.Code != http.StatusNoContent || len(approved.Result().Cookies()) != 0 {
						t.Fatal("QR approval failed or renewed the approving session")
					}
					// Repeated approval by a fresh session cannot overwrite the first approval.
					fresh := signedSessionCookieForTest(time.Now().Add(sessionTTL), "0")
					if serveRequest(handler, httptest.NewRequest(http.MethodPost, approvalPath, nil), fresh).Code != http.StatusNoContent {
						t.Fatal("repeated approval was not idempotent")
					}
					for range 2 {
						time.Sleep(time.Minute)
						rec := serveRequest(handler, httptest.NewRequest(http.MethodPost, "/api/auth/sign-in-requests/"+deviceToken+"/session", nil), nil)
						child := responseSessionForTest(t, rec)
						assertSessionForTest(t, child, expiresAt, count)
						if child.Value == parent.Value || child.MaxAge != int(time.Until(expiresAt)/time.Second) {
							t.Fatal("QR session reused a token or reset the cookie lifetime")
						}
						parent = child
					}
				}
				rec := serveRequest(handler, httptest.NewRequest(http.MethodGet, "/api/downloads", nil), parent)
				if rec.Code != http.StatusOK {
					t.Fatalf("QR session rejected: %d", rec.Code)
				}
				if count == maxSessionRenewals {
					if len(rec.Result().Cookies()) != 0 {
						t.Fatal("QR sign-in bypassed the renewal limit")
					}
				} else {
					assertSessionForTest(t, responseSessionForTest(t, rec), time.Now().Add(sessionTTL), count+1)
				}
			})
		})
	}
}

func TestQRSessionLogoutIsIndependent(t *testing.T) {
	for _, logoutFrom := range []string{"approver", "device"} {
		t.Run(logoutFrom, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				auth, handler := sessionServerForTest(t)
				parent := signedSessionCookieForTest(time.Now().Add(sessionTTL), "1")
				deviceToken, request, err := auth.startSignInRequest("https://cinemator.test", time.Now())
				if err != nil {
					t.Fatal(err)
				}
				approvalPath := "/api/auth/sign-in-approvals/" + request.approvalToken
				if rec := serveRequest(handler, httptest.NewRequest(http.MethodPost, approvalPath, nil), parent); rec.Code != http.StatusNoContent {
					t.Fatalf("approval status = %d, want 204", rec.Code)
				}
				sessionPath := "/api/auth/sign-in-requests/" + deviceToken + "/session"
				child := responseSessionForTest(t, serveRequest(handler, httptest.NewRequest(http.MethodPost, sessionPath, nil), nil))

				loggedOut, remaining := parent, child
				if logoutFrom == "device" {
					loggedOut, remaining = child, parent
				}
				if rec := serveRequest(handler, httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil), loggedOut); rec.Code != http.StatusNoContent {
					t.Fatalf("logout status = %d, want 204", rec.Code)
				}
				if rec := serveRequest(handler, httptest.NewRequest(http.MethodGet, "/api/downloads", nil), loggedOut); rec.Code != http.StatusUnauthorized {
					t.Fatalf("signed-out session status = %d, want 401", rec.Code)
				}
				if rec := serveRequest(handler, httptest.NewRequest(http.MethodGet, "/api/downloads", nil), remaining); rec.Code != http.StatusOK {
					t.Fatalf("other session status = %d, want 200", rec.Code)
				}
			})
		})
	}
}

func TestQRSessionCannotOutliveApproval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		auth, handler := sessionServerForTest(t)
		deviceToken, request, err := auth.startSignInRequest("https://cinemator.test", time.Now())
		if err != nil {
			t.Fatal(err)
		}
		parent := signedSessionCookieForTest(time.Now().Add(time.Second), "1")
		approvalPath := "/api/auth/sign-in-approvals/" + request.approvalToken
		if serveRequest(handler, httptest.NewRequest(http.MethodPost, approvalPath, nil), parent).Code != http.StatusNoContent {
			t.Fatal("approval failed")
		}
		time.Sleep(time.Second)
		if rec := serveRequest(handler, httptest.NewRequest(http.MethodPost, approvalPath, nil), parent); rec.Code != http.StatusUnauthorized {
			t.Fatal("expired session was allowed to approve QR sign-in")
		}
		rec := serveRequest(handler, httptest.NewRequest(http.MethodPost, "/api/auth/sign-in-requests/"+deviceToken+"/session", nil), nil)
		if rec.Code != http.StatusGone || len(rec.Result().Cookies()) != 0 {
			t.Fatalf("expired approving session produced status %d with %d cookies, want 410 without cookies", rec.Code, len(rec.Result().Cookies()))
		}
	})
}

func sessionServerForTest(t *testing.T) (*authenticator, http.Handler) {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("correct horse"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := newAuthenticator(string(hash), testSessionSecret)
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{auth: auth, mgr: fakeTorrentManager{}, cfg: config.Load()}
	return auth, server.handler()
}

func signedSessionCookieForTest(expiresAt time.Time, renewals string) *http.Cookie {
	nonce := base64.RawURLEncoding.EncodeToString(make([]byte, sessionNonceBytes))
	return signedSessionPayloadForTest(strings.Join([]string{
		sessionVersion, strconv.FormatInt(expiresAt.Unix(), 10), nonce, renewals, nonce,
	}, "."))
}

func signedSessionPayloadForTest(payload string) *http.Cookie {
	mac := hmac.New(sha256.New, []byte(testSessionSecret))
	mac.Write([]byte(payload))
	return &http.Cookie{Name: sessionCookieName, Value: payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))}
}

func responseSessionForTest(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	cookies := rec.Result().Cookies()
	if rec.Code != http.StatusNoContent && rec.Code != http.StatusOK || len(cookies) != 1 {
		t.Fatalf("session response = %d with %d cookies: %s", rec.Code, len(cookies), rec.Body.String())
	}
	return cookies[0]
}

func assertSessionForTest(t *testing.T, cookie *http.Cookie, expiresAt time.Time, renewals int) {
	t.Helper()
	parts := strings.Split(cookie.Value, ".")
	if len(parts) != 6 || parts[0] != sessionVersion || parts[1] != strconv.FormatInt(expiresAt.Unix(), 10) || parts[3] != strconv.Itoa(renewals) || !cookie.Expires.Equal(expiresAt) {
		t.Errorf("session does not have expected expiry %v and renewal count %d", expiresAt, renewals)
	}
}
