package backup

import (
	"context"
	"os"
	"testing"
)

func TestSMBDomainNormalization(t *testing.T) {
	for _, tc := range []struct{ raw, domain, wantUser, wantDomain string }{
		{"user", "", "user", ""},
		{`OFFICE\user`, "", "user", "OFFICE"},
		{"user", "OFFICE", "user", "OFFICE"},
		{`OFFICE\user`, "OFFICE", "user", "OFFICE"},
		{"user@office.example", "", "user@office.example", ""},
	} {
		in := CreateSource{Kind: "smb", Username: tc.raw, Domain: tc.domain}
		if err := normalizeSMBLogin(&in); err != nil {
			t.Fatal(err)
		}
		cred, err := smbCredentials(Settings{Username: in.Username}, "fixture")
		if err != nil || cred.User != tc.wantUser {
			t.Fatalf("user mismatch: %v", err)
		}
		if tc.wantDomain == "" && cred.Domain != nil {
			t.Fatal("missing domain must remain nil")
		}
		if tc.wantDomain != "" && (cred.Domain == nil || *cred.Domain != tc.wantDomain) {
			t.Fatal("wrong domain")
		}
	}
	bad := CreateSource{Kind: "smb", Username: `OFFICE\user`, Domain: "OTHER"}
	if normalizeSMBLogin(&bad) == nil {
		t.Fatal("ambiguous domain accepted")
	}
}

func TestRealSMBDomainLogin(t *testing.T) {
	host := os.Getenv("BACKUPHUB_TEST_SMB_DUAL_HOST")
	if host == "" {
		t.Skip("requires disposable Samba fixture")
	}
	user, password := os.Getenv("BACKUPHUB_TEST_SMB1_USER"), os.Getenv("BACKUPHUB_TEST_SMB1_PASSWORD")
	ctx := context.Background()
	for _, addr := range []string{host, os.Getenv("BACKUPHUB_TEST_SMB1_HOST"), os.Getenv("BACKUPHUB_TEST_SMB2_HOST")} {
		for _, input := range []CreateSource{{Kind: "smb", Username: user, Domain: "WORKGROUP"}, {Kind: "smb", Username: `WORKGROUP\` + user}} {
			if err := normalizeSMBLogin(&input); err != nil {
				t.Fatal(err)
			}
			c := Settings{Host: addr, Share: "fixture", Path: "subfolder", Username: input.Username}
			if err := captureSMB(ctx, c, password, t.TempDir()); err != nil {
				t.Fatalf("domain authentication/capture failed: %v", err)
			}
		}
	}
}

func TestSMBDomainEditKeepsSecretAndCanonicalLogin(t *testing.T) {
	requireIntegrationRestic(t)
	svc := serviceFixture(t)
	ctx := context.Background()
	in := CreateSource{Name: "Fixture", Kind: "smb", Host: "files.local", Share: "data", Username: `OFFICE\user`, Password: "fixture-only-password"}
	src, err := svc.Create(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if src.Domain != "OFFICE" || src.Username != in.Username {
		t.Fatalf("create: %+v", src)
	}
	_, settings, ref, err := svc.source(ctx, src.ID)
	if err != nil || ref == "" || settings.Username != in.Username {
		t.Fatal("missing persisted login or secret")
	}
	in.Username = "user"
	in.Domain = "OFFICE"
	in.Password = ""
	updated, err := svc.UpdateSource(ctx, src.ID, in)
	if err != nil {
		t.Fatal(err)
	}
	_, settings, ref2, err := svc.source(ctx, src.ID)
	if err != nil || ref2 != ref || settings.Username != `OFFICE\user` || updated.Domain != "OFFICE" {
		t.Fatalf("update changed login or secret reference: %+v %v", updated, err)
	}
	secret, err := svc.vault.Get(ctx, ref2)
	if err != nil || string(secret) != "fixture-only-password" {
		t.Fatal("stored credential changed")
	}
	listed, err := svc.ListSources(ctx)
	if err != nil || len(listed) != 1 || listed[0].Domain != "OFFICE" {
		t.Fatalf("list: %+v %v", listed, err)
	}
}
