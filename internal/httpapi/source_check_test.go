package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mirivlad/BackupHub/internal/auth"
	"github.com/mirivlad/BackupHub/internal/backup"
	"github.com/mirivlad/BackupHub/internal/vault"
)

func TestSourceConnectionCheckRequiresAdminAndCSRF(t *testing.T) {
	if _, err := exec.LookPath("restic"); err != nil {
		t.Skip("Restic unavailable")
	}
	_, c := testServer(t)
	defer c.Close()
	ctx := context.Background()
	v, err := vault.Open(c)
	if err != nil {
		t.Fatal(err)
	}
	s, err := backup.New(ctx, c, v, "", "")
	if err != nil {
		t.Fatal(err)
	}
	h := NewWithBackup(c, v, s)
	token, _, err := auth.New(c).IssueBootstrap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	user, err := auth.New(c).CreateAdmin(ctx, token, "admin", "a-long-correct-test-password")
	if err != nil {
		t.Fatal(err)
	}
	login := request(t, h, "POST", "/api/v1/auth/login", `{"username":"admin","password":"a-long-correct-test-password"}`)
	if login.Code != 200 {
		t.Fatalf("login: %d", login.Code)
	}
	var csrf string
	for _, cookie := range login.Result().Cookies() {
		if cookie.Name == csrfCookie {
			csrf = cookie.Value
		}
	}
	src, err := s.Create(ctx, backup.CreateSource{Name: "Fixture", Kind: "local", Path: filepath.Join(t.TempDir(), "missing")})
	if err != nil {
		t.Fatal(err)
	}
	url := "/api/v1/backup/sources/" + src.ID + "/check"
	send := func(method, header string, want int, cookies bool) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, url, nil)
		if cookies {
			for _, cookie := range login.Result().Cookies() {
				r.AddCookie(cookie)
			}
		}
		r.Header.Set("X-BackupHub-CSRF", header)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s: got %d want %d: %s", method, w.Code, want, w.Body.String())
		}
		return w
	}
	send("POST", "", http.StatusUnauthorized, false)
	send("POST", "", http.StatusForbidden, true)
	if _, err = c.DB.Exec("UPDATE users SET role='viewer' WHERE id=?", user.ID); err != nil {
		t.Fatal(err)
	}
	send("POST", csrf, http.StatusForbidden, true)
	var n int
	if err = c.DB.QueryRow("SELECT COUNT(*) FROM source_access_checks").Scan(&n); err != nil || n != 0 {
		t.Fatalf("unauthorized probe: %d %v", n, err)
	}
	if _, err = c.DB.Exec("UPDATE users SET role='administrator' WHERE id=?", user.ID); err != nil {
		t.Fatal(err)
	}
	send("GET", csrf, http.StatusMethodNotAllowed, true)
	w := send("POST", csrf, http.StatusOK, true)
	var result backup.SourceAccessCheck
	if err = json.Unmarshal(w.Body.Bytes(), &result); err != nil || result.Status != "missing" || result.CheckedAt == "" {
		t.Fatalf("unexpected result %+v %v", result, err)
	}
	list := request(t, h, "GET", "/api/v1/backup/sources", "", login.Result().Cookies()...)
	var data struct {
		Sources []backup.Source `json:"sources"`
	}
	if list.Code != 200 {
		t.Fatalf("list: %d", list.Code)
	}
	if err = json.Unmarshal(list.Body.Bytes(), &data); err != nil || len(data.Sources) != 1 || data.Sources[0].AccessCheckedAt != result.CheckedAt {
		t.Fatalf("stored result unavailable: %+v %v", data, err)
	}
}
