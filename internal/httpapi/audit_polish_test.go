package httpapi

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/mirivlad/BackupHub/internal/audit"
	"github.com/mirivlad/BackupHub/internal/auth"
)

func TestAuditFailedLoginAndPermissions(t *testing.T) {
	h, c := testServer(t)
	defer c.Close()
	ctx := t.Context()
	store := auth.New(c)
	token, _, err := store.IssueBootstrap(ctx)
	if err != nil {
		t.Fatal(err)
	}
	u, err := store.CreateAdmin(ctx, token, "auditadmin", "fixture-long-password")
	if err != nil {
		t.Fatal(err)
	}
	if w := request(t, h, "POST", "/api/v1/auth/login", `{"username":"auditadmin","password":"never-store-this-secret"}`); w.Code != 401 {
		t.Fatal(w.Code)
	}
	login := request(t, h, "POST", "/api/v1/auth/login", `{"username":"auditadmin","password":"fixture-long-password"}`)
	if login.Code != 200 {
		t.Fatal(login.Code)
	}
	cookies := login.Result().Cookies()
	get := func(path string) *struct{ Events []audit.Event } {
		t.Helper()
		w := request(t, h, "GET", path, "", cookies...)
		if w.Code != 200 {
			t.Fatalf("audit: %d %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "never-store-this-secret") || strings.Contains(w.Body.String(), "fixture-long-password") {
			t.Fatal("credential leaked")
		}
		var result struct{ Events []audit.Event }
		if e := json.Unmarshal(w.Body.Bytes(), &result); e != nil {
			t.Fatal(e)
		}
		return &result
	}
	events := get("/api/v1/audit?limit=100").Events
	if len(events) != 3 || events[1].Action != "auth.login_failed" || events[1].Details.Result != "failed" || events[1].Details.AttemptedLogin != "auditadmin" || events[1].Actor != "" {
		t.Fatalf("audit events: %+v", events)
	}
	if _, err = c.DB.Exec("UPDATE users SET role='viewer' WHERE id=?", u.ID); err != nil {
		t.Fatal(err)
	}
	if w := request(t, h, http.MethodGet, "/api/v1/audit", "", cookies...); w.Code != 403 {
		t.Fatalf("viewer audit status %d", w.Code)
	}
}
