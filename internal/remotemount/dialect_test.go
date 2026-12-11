package remotemount

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestSMBAttempts(t *testing.T) {
	for _, c := range []struct {
		mode, last string
		want       []string
	}{
		{"", "", []string{"auto", "2.0"}},
		{"auto", "2.0", []string{"2.0", "auto"}},
		{"auto", "3.1.1", []string{"3.1.1", "auto", "2.0"}},
		{"2.0", "3.1.1", []string{"2.0"}},
		{"3.02", "2.0", []string{"3.02"}},
	} {
		if got := smbAttempts(c.mode, c.last); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%v != %v", got, c.want)
		}
	}
	if ValidSMBDialect("1.0") || ValidSMBDialect("2.0,sec=none") {
		t.Fatal("unsafe version")
	}
}
func TestMountFailureClassification(t *testing.T) {
	for _, c := range []struct{ stderr, kind, code string }{
		{"mount error(95): Operation not supported", "smb", "mount_protocol"},
		{"mount error(13): Permission denied", "smb", "source_permission_denied"},
		{"mount error(2): No such file or directory", "smb", "mount_path"},
		{"mount error(110): Connection timed out", "smb", "operation_timeout"},
		{"mount error(111): Connection refused", "smb", "network_unavailable"},
		{"mount error(95): Operation not supported", "sftp", "mount_failed"},
		{"untrusted password=secret", "smb", "mount_failed"},
	} {
		got := classifyMountFailure(context.Background(), c.kind, c.stderr, errors.New("failed"))
		var me *MountError
		if !errors.As(got, &me) || me.Code != c.code || strings.Contains(got.Error(), "secret") {
			t.Fatalf("%v", got)
		}
	}
}
func TestSMBMountCommandUTF8(t *testing.T) {
	r := Request{Key: strings.Repeat("a", 64), Kind: "smb", Host: "files.local", Share: "общ", Path: "Документы", Username: "user", Password: "fixture-only", SMBDialect: "2.0"}
	if e := validate(r); e != nil {
		t.Fatal(e)
	}
	cmd, e := mountCommand(context.Background(), r, Target(r.Key), "1000", "1000", t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	args := strings.Join(cmd.Args, " ")
	for _, want := range []string{"//files.local/общ/Документы", "vers=2.0", "iocharset=utf8", "sec=ntlmsspi", "ro,nosuid,nodev,noexec"} {
		if !strings.Contains(args, want) {
			t.Fatalf("missing %s", want)
		}
	}
	if strings.Contains(args, r.Password) {
		t.Fatal("password exposed in argv")
	}
	r.SMBDialect = "1.0"
	if validate(r) == nil {
		t.Fatal("SMB1 mount allowed")
	}
	r.SMBDialect = "auto"
	cmd, e = mountCommand(context.Background(), r, Target(r.Key), "1000", "1000", t.TempDir())
	if e != nil || !strings.Contains(strings.Join(cmd.Args, " "), "vers=default") {
		t.Fatal("auto negotiation not used", e)
	}
}
func TestMountIdentityDialectUTF8(t *testing.T) {
	target := Target(strings.Repeat("a", 64))
	id, e := readIdentity("40 21 0:44 / "+target+" ro,nosuid,nodev,noexec - cifs //server/общ ro,vers=2.0,sec=ntlmsspi\n", target, "smb")
	if e != nil || id.Dialect != "2.0" || id.Source != "//server/общ" {
		t.Fatalf("%+v %v", id, e)
	}
}
